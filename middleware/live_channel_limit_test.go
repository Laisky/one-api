package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// enableChannelRateLimit turns the per-channel limiter on, backed by process
// memory, for one test and restores the previous settings afterwards; call
// useMiniredis after it to switch the backend. Parameters: t is the test handle.
func enableChannelRateLimit(t *testing.T) {
	t.Helper()
	enabled, disabled, duration := config.ChannelRateLimitEnabled, config.RateLimitDisabled, config.ChannelRateLimitDuration
	config.ChannelRateLimitEnabled, config.RateLimitDisabled, config.ChannelRateLimitDuration = true, false, 3600
	redisEnabled := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() {
		common.SetRedisEnabled(redisEnabled)
		config.ChannelRateLimitEnabled, config.RateLimitDisabled, config.ChannelRateLimitDuration = enabled, disabled, duration
	})
}

// createLimitedLiveChannel stores a live-capable channel admitting limit
// requests per window. Its key is unique so the process-wide in-memory limiter
// starts empty for every test run. Parameters: t is the test handle, db the
// database, id the channel id and limit the per-channel allowance.
// Returns: the stored channel.
func createLimitedLiveChannel(t *testing.T, db *gorm.DB, id, limit int) *model.Channel {
	t.Helper()
	channel := createLiveTestChannel(t, db, id, channeltype.OpenAI, liveTestModel, 100, "")
	channel.Key, channel.RateLimit = "sk-"+strings.ReplaceAll(uuid.NewString(), "-", ""), &limit
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", id).
		Updates(map[string]any{"key": channel.Key, "ratelimit": limit}).Error)
	return channel
}

// useMiniredis points the limiter at an isolated Redis server for one test.
// Parameters: t is the test handle. Returns: the server, for fault injection.
func useMiniredis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	previous, enabled := common.RDB, common.IsRedisEnabled()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	common.RDB = client
	common.SetRedisEnabled(true)
	t.Cleanup(func() {
		common.RDB = previous
		common.SetRedisEnabled(enabled)
		require.NoError(t, client.Close())
	})
	return server
}

// TestSelectLiveSessionChannelAppliesChannelRateLimit verifies that a deferred
// Live handshake consumes the selected channel's budget exactly once, shares it
// with query-hinted handshakes, and is refused with a RateLimited error (never
// an HTTP response) once the budget is spent, on both limiter backends.
// Parameters: t is the test handle.
func TestSelectLiveSessionChannelAppliesChannelRateLimit(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			db := setupLiveChannelTestDB(t)
			enableChannelRateLimit(t)
			if backend == "redis" {
				useMiniredis(t)
			}
			user := createLiveTestUser(t, db, 881)
			channel := createLimitedLiveChannel(t, db, 882, 3)

			for attempt, target := range []string{"/v1/live/sessions", "/v1/live/sessions?model=" + liveTestModel, "/v1/live/sessions"} {
				c, err, rec := serveLiveHandshake(t, target, 0, user.Id, liveTestModel)
				require.NotNil(t, c, "handshake %d is within the budget: %s", attempt, rec.Body)
				require.NoError(t, err, "handshake %d is within the budget", attempt)
				require.Equal(t, channel.Id, c.GetInt(ctxkey.ChannelId))
			}

			c, err, rec := serveLiveHandshake(t, "/v1/live/sessions", 0, user.Id, liveTestModel)
			require.NotNil(t, c)
			require.Error(t, err, "the deferred handshake must not bypass the channel limit")
			require.Equal(t, errkind.RateLimited, errkind.Of(err))
			require.Contains(t, err.Error(), "rate limit exceeded")
			require.Zero(t, rec.Body.Len(), "the connection is hijacked: no HTTP response may be written")
			require.Empty(t, rec.Header().Get("Retry-After"))

			c, _, rec = serveLiveHandshake(t, "/v1/live/sessions?model="+liveTestModel, 0, user.Id, liveTestModel)
			require.Nil(t, c, "deferred and hinted handshakes share one budget")
			require.Equal(t, http.StatusTooManyRequests, rec.Code)

			// An admin pin selects the channel but does not lift its limit.
			_, err, _ = serveLiveHandshake(t, "/v1/live/sessions", channel.Id, user.Id, liveTestModel)
			require.Equal(t, errkind.RateLimited, errkind.Of(err))
		})
	}
}

// TestSelectLiveSessionChannelRateLimitDisabled verifies that a deferred Live
// handshake is not limited when channel limiting is off, when all limits are
// disabled, or when the channel sets no limit. Parameters: t is the test handle.
func TestSelectLiveSessionChannelRateLimitDisabled(t *testing.T) {
	cases := []struct {
		name  string
		limit int
		setup func()
	}{
		{"channel limiting off", 1, func() { config.ChannelRateLimitEnabled = false }},
		{"all limits disabled", 1, func() { config.RateLimitDisabled = true }},
		{"channel without limit", 0, func() {}},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupLiveChannelTestDB(t)
			enableChannelRateLimit(t)
			tc.setup()
			user := createLiveTestUser(t, db, 883)
			createLimitedLiveChannel(t, db, 884+index, tc.limit)
			for range 3 {
				_, err, _ := serveLiveHandshake(t, "/v1/live/sessions", 0, user.Id, liveTestModel)
				require.NoError(t, err)
			}
		})
	}
}

// TestSelectLiveSessionChannelRateLimitBackendFailure verifies that a limiter
// outage refuses a deferred handshake as a server error, as ChannelRateLimit
// does over HTTP, instead of admitting it or blaming the client.
// Parameters: t is the test handle.
func TestSelectLiveSessionChannelRateLimitBackendFailure(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	enableChannelRateLimit(t)
	user := createLiveTestUser(t, db, 887)
	createLimitedLiveChannel(t, db, 888, 5)
	server := useMiniredis(t)
	server.SetError("ERR synthetic Redis failure")

	c, err, rec := serveLiveHandshake(t, "/v1/live/sessions", 0, user.Id, liveTestModel)
	require.NotNil(t, c)
	require.ErrorContains(t, err, "ERR synthetic Redis failure")
	require.False(t, errkind.IsClient(err))
	require.Zero(t, rec.Body.Len())
}

// TestLiveChannelRateLimitCountsRoutedRequestsOnce verifies that query-hinted
// WebSocket handshakes and WebRTC session creations, which ChannelRateLimit
// already counted, are not counted again. Parameters: t is the test handle.
func TestLiveChannelRateLimitCountsRoutedRequestsOnce(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	enableChannelRateLimit(t)
	user := createLiveTestUser(t, db, 891)
	createLimitedLiveChannel(t, db, 892, 4)

	createWebRTC := func() int {
		engine := gin.New()
		engine.POST("/v1/live/sessions", func(c *gin.Context) {
			gmw.SetLogger(c, logger.Logger)
			c.Set(ctxkey.Id, user.Id)
			c.Set(ctxkey.TokenId, 906)
			c.Set(ctxkey.RequestModel, liveTestModel)
			c.Next()
		}, Distribute(), ChannelRateLimit(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
		req := httptest.NewRequest(http.MethodPost, "/v1/live/sessions", strings.NewReader(liveWebRTCTestBody))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec.Code
	}

	for range 2 {
		c, err, rec := serveLiveHandshake(t, "/v1/live/sessions?model="+liveTestModel, 0, user.Id, liveTestModel)
		require.NotNil(t, c, rec.Body.String())
		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, createWebRTC())
	}
	require.Equal(t, http.StatusTooManyRequests, createWebRTC(), "the fifth request exceeds a budget of four")
}

// TestDeferredLiveChannelRateLimitMatchesHinted verifies that a deferred and a
// query-hinted Live handshake draw on one channel budget in either order, on both
// limiter backends, and that a deferred refusal writes no HTTP response.
// Parameters: t is the test handle.
func TestDeferredLiveChannelRateLimitMatchesHinted(t *testing.T) {
	const deferred, hinted = "/v1/live/sessions", "/v1/live/sessions?model=" + liveTestModel
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			db := setupLiveChannelTestDB(t)
			enableChannelRateLimit(t)
			if backend == "redis" {
				useMiniredis(t)
			}
			user := createLiveTestUser(t, db, 893)
			for index, admitted := range [][]string{{hinted}, {deferred, hinted}} {
				channel := createLimitedLiveChannel(t, db, 894+index, len(admitted))
				for _, target := range admitted {
					c, err, rec := serveLiveHandshake(t, target, channel.Id, user.Id, liveTestModel)
					require.NotNil(t, c, rec.Body.String())
					require.NoError(t, err)
				}
				c, err, rec := serveLiveHandshake(t, deferred, channel.Id, user.Id, liveTestModel)
				require.NotNil(t, c)
				require.Equal(t, errkind.RateLimited, errkind.Of(err))
				require.Zero(t, rec.Body.Len(), "deferred admission cannot write an HTTP response")
				require.Equal(t, http.StatusOK, rec.Code, "the refusal is left to the session's own error event")
			}
		})
	}
}
