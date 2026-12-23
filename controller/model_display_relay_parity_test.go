package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gutils "github.com/Laisky/go-utils/v7"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/singleflight"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/middleware"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// displayParityBalance is the starting user and token quota of every relay
// parity case; it is large enough that no case is refused for funds.
const displayParityBalance = int64(1_000_000_000_000)

// displayParityRequestID is the request id of the single relayed request of a case.
const displayParityRequestID = "display-relay-parity"

// displayParityCase describes one channel, one client request and the fake
// upstream that answers it.
type displayParityCase struct {
	// channelType, baseURL, models, mapping and configs describe the
	// persisted channel; an empty baseURL selects a fixture host.
	channelType int
	baseURL     string
	models      string
	mapping     map[string]string
	configs     map[string]dbmodel.ModelConfigLocal
	// clientModel is the advertised model the client requests and the display lists.
	clientModel string
	// path, body and contentType are the client request.
	path, body, contentType string
	// upstreamPath is the provider path the relay must call with POST.
	upstreamPath string
	// respond answers the provider request.
	respond func(r *http.Request) *http.Response
	// unlisted states that billing refuses clientModel on this channel, so
	// the display must not list it.
	unlisted bool
}

// displayParityResult is one case's displayed entry and real relay charge.
type displayParityResult struct {
	display ModelDisplayInfo
	// listing is the channel's displayed models, identical for anonymous and
	// logged-in viewers.
	listing     map[string]ModelDisplayInfo
	charge      int64
	upstreamHit int
	status      int
	body        string
	consume     *dbmodel.Log
}

// jsonUpstream returns a fake provider answer with a JSON body.
// Parameters: body is the provider's JSON response. Returns: the responder.
func jsonUpstream(body string) func(r *http.Request) *http.Response {
	return func(r *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r}
	}
}

// runDisplayParityRelay persists the case's channel in an isolated ledger,
// reads its GET /api/models/display entry through the real handler, then
// drives one real relay request (registered adaptor, real billing) against
// the fake upstream. Parameters: t is the test handle and tc the case.
// Returns: the displayed entry and the settled charge.
func runDisplayParityRelay(t *testing.T, tc displayParityCase) displayParityResult {
	t.Helper()
	previousGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(previousGinMode) })

	base := tc.baseURL
	if base == "" {
		base = "https://display-parity.invalid"
	}
	priority := int64(10)
	ch := &dbmodel.Channel{Id: 93001, Name: "display-parity", Type: tc.channelType, Status: dbmodel.ChannelStatusEnabled,
		Models: tc.models, Group: "default", Priority: &priority, BaseURL: &base, Key: "display-parity-key"}
	if len(tc.mapping) > 0 {
		encoded, err := json.Marshal(tc.mapping)
		require.NoError(t, err)
		mapping := string(encoded)
		ch.ModelMapping = &mapping
	}
	if tc.configs != nil {
		require.NoError(t, ch.SetModelPriceConfigs(tc.configs))
	}
	incidentBodyResetRoutingFixture(t, []*dbmodel.Channel{ch}, false)
	require.NoError(t, dbmodel.DB.AutoMigrate(&dbmodel.AsyncTaskBinding{}))
	// Production initializes the global (layer 3) catalog at startup.
	relay.InitializeGlobalPricing()
	require.NoError(t, dbmodel.DB.Model(&dbmodel.User{}).Where("id = ?", 92001).Update("quota", displayParityBalance).Error)
	require.NoError(t, dbmodel.DB.Model(&dbmodel.Token{}).Where("id = ?", 92002).Update("remain_quota", displayParityBalance).Error)

	anonymousModelsDisplayCache = gutils.NewExpCache[map[string]ChannelModelsDisplayInfo](context.Background(), time.Minute)
	anonymousModelsDisplayGroup = singleflight.Group{}
	// Every case reuses one channel id and group: drop the in-process group
	// model listing an earlier case cached so the logged-in view reads this one.
	dbmodel.InvalidateChannelModelCachesWithContext(context.Background(), ch.Group)
	key := channeltype.IdToName(ch.Type) + ":" + ch.Name
	listing := fetchModelsDisplay(t, 0, "").Data[key].Models
	require.Equal(t, listing, fetchModelsDisplay(t, 92001, "").Data[key].Models, "anonymous and logged-in viewers see one listing")
	if tc.unlisted {
		require.NotContains(t, listing, tc.clientModel, "the display must not list a model billing refuses")
	} else {
		require.Contains(t, listing, tc.clientModel, "the display must list the advertised model")
	}

	result := displayParityResult{display: listing[tc.clientModel], listing: listing}
	client.HTTPClient = &http.Client{Transport: incidentBodyResetRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, err := io.Copy(io.Discard, r.Body)
			require.NoError(t, err)
		}
		if r.Method != http.MethodPost {
			// Asynchronous task polls are not billed; report the task as pending.
			return jsonUpstream(`{"task_status":"PROCESSING","status":"queued"}`)(r), nil
		}
		require.Equal(t, tc.upstreamPath, r.URL.Path, "the relay must call the provider endpoint")
		result.upstreamHit++
		return tc.respond(r), nil
	})}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	lg, err := glog.New(glog.WithName("display-relay-parity"), glog.WithLevel(glog.LevelInfo))
	require.NoError(t, err)
	c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
	gmw.SetLogger(c, lg)
	contentType := tc.contentType
	if contentType == "" {
		contentType = "application/json"
	}
	c.Request.Header.Set("Content-Type", contentType)
	for key, value := range map[string]any{ctxkey.Id: 92001, ctxkey.TokenId: 92002, ctxkey.TokenName: "incident-fixture-token",
		ctxkey.Group: "default", ctxkey.RequestModel: tc.clientModel, ctxkey.RequestId: displayParityRequestID,
		ctxkey.TokenQuota: displayParityBalance, ctxkey.TokenQuotaUnlimited: false,
		ctxkey.UserObj: &dbmodel.User{Id: 92001, Quota: displayParityBalance}, ctxkey.Username: "incident-fixture-owner"} {
		c.Set(key, value)
	}
	middleware.SetupContextForSelectedChannel(c, ch, tc.clientModel)
	Relay(c)
	incidentBodyResetDrain(t)

	result.status, result.body = recorder.Code, recorder.Body.String()
	var owner dbmodel.User
	require.NoError(t, dbmodel.DB.First(&owner, 92001).Error)
	result.charge = displayParityBalance - owner.Quota
	var rows []dbmodel.Log
	require.NoError(t, dbmodel.LOG_DB.Where("request_id = ? AND type = ?", displayParityRequestID, dbmodel.LogTypeConsume).Find(&rows).Error)
	if len(rows) == 1 {
		result.consume = &rows[0]
	}
	return result
}

// requireDisplayParitySettled asserts the relay dispatched once, succeeded and
// settled one consume row equal to the debit. Parameters: t is the test handle
// and res the case result. Returns: nothing.
func requireDisplayParitySettled(t *testing.T, res displayParityResult) {
	t.Helper()
	require.Equal(t, http.StatusOK, res.status, res.body)
	require.Equal(t, 1, res.upstreamHit, "exactly one provider dispatch")
	require.NotNil(t, res.consume, "one consume row")
	require.EqualValues(t, res.charge, res.consume.Quota, "the consume row equals the debit")
}

// displayTokenUsage is one token receipt quoted from the display.
type displayTokenUsage struct {
	prompt, cached, completion, write5m, write1h int
}

// displayedTokenPrices returns the USD-per-1M token prices the display quotes
// for usage: the active time window's overlay when one is shown as active,
// then the last displayed tier row the usage reaches. Parameters: info is the
// displayed entry and u the receipt. Returns: input, cached-input, output and
// 5-minute and 1-hour cache-write prices; a zero cache price means the input
// price, as billing settles it.
func displayedTokenPrices(info ModelDisplayInfo, u displayTokenUsage) (input, cached, output, write5m, write1h float64) {
	input, cached, output = info.InputPrice, info.CachedInputPrice, info.OutputPrice
	write5m, write1h = info.CacheWrite5mPrice, info.CacheWrite1hPrice
	cachedFollowsInput := cached == input
	tiers := info.Tiers
	if info.ActiveTimeWindow != "" {
		for _, window := range info.TimeWindows {
			if window.Name != info.ActiveTimeWindow {
				continue
			}
			overlay := window.Overlay
			if overlay.InputPrice != 0 {
				input = overlay.InputPrice
			}
			if overlay.OutputPrice != 0 {
				output = overlay.OutputPrice
			}
			if overlay.CachedInputPrice != 0 {
				cached, cachedFollowsInput = overlay.CachedInputPrice, false
			}
			write5m = cmpOr(overlay.CacheWrite5mPrice, write5m)
			write1h = cmpOr(overlay.CacheWrite1hPrice, write1h)
			tiers = overlay.Tiers
			break
		}
	}
	for _, row := range tiers {
		if u.prompt < row.InputTokenThreshold || u.completion < row.OutputTokenThreshold {
			continue
		}
		input, output = row.InputPrice, row.OutputPrice
		if row.CachedInputPrice != 0 {
			cached, cachedFollowsInput = row.CachedInputPrice, false
		}
		write5m = cmpOr(row.CacheWrite5mPrice, write5m)
		write1h = cmpOr(row.CacheWrite1hPrice, write1h)
	}
	if cachedFollowsInput {
		cached = input
	}
	return input, cached, output, write5m, write1h
}

// cmpOr returns value when it is non-zero and fallback otherwise.
// Parameters: value and fallback are prices. Returns: the selected price.
func cmpOr(value, fallback float64) float64 {
	if value != 0 {
		return value
	}
	return fallback
}

// displayedTokenQuote prices a token receipt from the displayed prices the way
// billing settles it: uncached prompt tokens at the input price, cached
// tokens at the cached price and cache writes at their write price (the
// input price when none is displayed). Parameters: info is the displayed
// entry and u the receipt, whose prompt count includes cached and written
// tokens. Returns: the quota, rounded up once as billing does.
func displayedTokenQuote(info ModelDisplayInfo, u displayTokenUsage) int64 {
	input, cached, output, write5m, write1h := displayedTokenPrices(info, u)
	write5m, write1h = cmpOr(write5m, input), cmpOr(write1h, input)
	uncached := u.prompt - u.cached - u.write5m - u.write1h
	cost := float64(uncached)*input + float64(u.cached)*cached + float64(u.completion)*output +
		float64(u.write5m)*write5m + float64(u.write1h)*write1h
	return int64(math.Ceil(cost * ratio.MilliTokensUsd))
}

// chatCompletionReceipt returns an OpenAI chat completion body with the usage
// of u. Parameters: model is the echoed model and u the receipt. Returns: JSON.
func chatCompletionReceipt(model string, u displayTokenUsage) string {
	usage := map[string]any{"prompt_tokens": u.prompt, "completion_tokens": u.completion, "total_tokens": u.prompt + u.completion}
	if u.cached > 0 {
		usage["prompt_tokens_details"] = map[string]any{"cached_tokens": u.cached}
	}
	body, err := json.Marshal(map[string]any{"id": "chatcmpl-display-parity", "object": "chat.completion", "created": 1, "model": model,
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "parity"}, "finish_reason": "stop"}},
		"usage":   usage})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// chatParityCase builds a Chat Completions case on an OpenAI-compatible
// channel. Parameters: models, mapping and configs describe the channel,
// clientModel the requested model and u the provider receipt. The provider names the
// model it was sent, which is the mapped one, never an alias. Returns: the case.
func chatParityCase(channelType int, models string, mapping map[string]string, configs map[string]dbmodel.ModelConfigLocal, clientModel string, u displayTokenUsage) displayParityCase {
	return displayParityCase{channelType: channelType, models: models, mapping: mapping, configs: configs, clientModel: clientModel,
		path: "/v1/chat/completions", upstreamPath: "/v1/chat/completions",
		body:    `{"model":"` + clientModel + `","max_tokens":64,"messages":[{"role":"user","content":"display parity"}]}`,
		respond: jsonUpstream(chatCompletionReceipt(cmp.Or(mapping[clientModel], clientModel), u))}
}

// TestModelsDisplayAliasPricingMatchesRelayCharge pins the model_mapping
// contract: billing prices an alias by its mapped upstream model's
// model_configs entry, so the display must quote that entry for the alias and
// ignore an entry keyed by the alias itself.
func TestModelsDisplayAliasPricingMatchesRelayCharge(t *testing.T) {
	m := ratio.MilliTokensUsd
	usage := displayTokenUsage{prompt: 1000, completion: 500}
	mapping := map[string]string{"alias-chat": "real-chat"}
	for _, tc := range []struct {
		name    string
		configs map[string]dbmodel.ModelConfigLocal
	}{
		{name: "keyed_by_alias", configs: map[string]dbmodel.ModelConfigLocal{"alias-chat": {Ratio: 4 * m, CompletionRatio: 3}}},
		{name: "keyed_by_real", configs: map[string]dbmodel.ModelConfigLocal{"real-chat": {Ratio: 4 * m, CompletionRatio: 3}}},
		{name: "keyed_by_both", configs: map[string]dbmodel.ModelConfigLocal{
			"alias-chat": {Ratio: 4 * m, CompletionRatio: 3},
			"real-chat":  {Ratio: 2 * m, CompletionRatio: 2},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, chatParityCase(channeltype.OpenAICompatible, "alias-chat", mapping, tc.configs, "alias-chat", usage))
			requireDisplayParitySettled(t, res)
			require.Equal(t, res.charge, displayedTokenQuote(res.display, usage),
				"the alias display must quote the real relay charge (display input %.4f output %.4f)", res.display.InputPrice, res.display.OutputPrice)
		})
	}
}
