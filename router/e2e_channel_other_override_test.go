package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

const (
	// overrideChannelID and overrideAdminID identify the channel under edit and
	// the root administrator who saves it.
	overrideChannelID = 939951
	overrideAdminID   = 939952
	// overrideAdminToken is the administrator's dashboard access token.
	overrideAdminToken = "e2e-override-admin-access-token"
	// overrideKeptHeader is an unrelated config key (a channel custom header)
	// every stored config carries. It must survive every save and still reach
	// the provider, proving the editor round-trips the rest of config.
	overrideKeptHeader = "X-E2e-Kept-Config"
	// overrideCasesPath is the shared editor/backend contract fixture.
	overrideCasesPath = "../test/testdata/channel_other_override_cases.json"
	// overrideAliPath is the DashScope native text-generation path.
	overrideAliPath = "/api/v1/services/aigc/text-generation/generation"
)

// overridePayload is the legacy `other` value and the typed config override
// (nil when the config holds no override member) one editor save sends.
type overridePayload struct {
	Other    string  `json:"other"`
	Override *string `json:"override"`
}

// overrideStored is a channel row as stored: the legacy `other` value and the
// raw config text, which may repeat or misspell an override key or be malformed.
type overrideStored struct {
	Other  string `json:"other"`
	Config string `json:"config"`
}

// overrideCase is one case of the shared contract fixture.
type overrideCase struct {
	Name        string         `json:"name"`
	Type        int            `json:"type"`
	OverrideKey string         `json:"override_key"`
	Stored      overrideStored `json:"stored"`
	// ServedConfig is the exact config text GET /api/channel/:id returns.
	ServedConfig string          `json:"served_config"`
	Edit         *string         `json:"edit"`
	Displayed    string          `json:"displayed"`
	Payload      overridePayload `json:"payload"`
	Effective    string          `json:"effective"`
}

// overrideProvider describes how one channel type is served and observed.
type overrideProvider struct {
	// key is the typed config key that overrides `other` for this type.
	key string
	// baseURL and modelName configure the channel row and the client request.
	baseURL, modelName string
	// httpRelay reports whether the type is relayed over HTTP. Xunfei speaks
	// websockets, so only its resolved relay config is asserted.
	httpRelay bool
	// path is the upstream path an HTTP relay must reach.
	path string
	// observe asserts the value the provider actually received.
	observe func(t *testing.T, sent overrideUpstreamRequest, call e2eCall, effective string)
}

// overrideProviders maps every fixture channel type to its provider surface.
var overrideProviders = map[int]overrideProvider{
	channeltype.Azure: {
		key: "api_version", baseURL: e2eAzureBase, modelName: e2eMiniModel, httpRelay: true,
		path: "/openai/deployments/" + e2eMiniModel + "/chat/completions",
		observe: func(t *testing.T, sent overrideUpstreamRequest, _ e2eCall, effective string) {
			t.Helper()
			require.Equal(t, []string{effective}, sent.URL.Query()["api-version"], "Azure must receive the effective api-version; url=%s", sent.URL)
		},
	},
	channeltype.Ali: {
		key: "plugin", baseURL: "https://dashscope.aliyuncs.com", modelName: "qwen-plus", httpRelay: true,
		path: overrideAliPath,
		observe: func(t *testing.T, sent overrideUpstreamRequest, _ e2eCall, effective string) {
			t.Helper()
			if effective == "" {
				require.Empty(t, sent.Header.Values("X-DashScope-Plugin"), "an empty plugin must not be sent to DashScope")
				return
			}
			require.Equal(t, []string{effective}, sent.Header.Values("X-DashScope-Plugin"), "DashScope must receive the effective plugin")
		},
	},
	channeltype.AIProxyLibrary: {
		key: "library_id", baseURL: e2eAIProxyBase, modelName: e2eMiniModel, httpRelay: true,
		path: "/api/library/ask",
		observe: func(t *testing.T, _ overrideUpstreamRequest, call e2eCall, effective string) {
			t.Helper()
			require.Equal(t, effective, call.Body["libraryId"], "the AIProxy library must receive the effective libraryId; body=%s", call.Raw)
		},
	},
	channeltype.Xunfei: {key: "api_version", baseURL: "https://spark-api.xf-yun.com", modelName: "Spark-Lite"},
}

// overrideUpstreamRequest is the URL and headers of one dispatched request.
type overrideUpstreamRequest struct {
	URL    *url.URL
	Header http.Header
}

// overrideUpstreamRecorder wraps the fake upstream's transport to capture the
// query and headers e2eUpstream does not record.
type overrideUpstreamRecorder struct {
	inner    http.RoundTripper
	mu       sync.Mutex
	requests []overrideUpstreamRequest
}

// RoundTrip records req and forwards it unchanged. Parameters: req is the
// outbound provider request. Returns: the inner transport's response or its
// wrapped error.
func (r *overrideUpstreamRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	sentURL := *req.URL
	r.mu.Lock()
	r.requests = append(r.requests, overrideUpstreamRequest{URL: &sentURL, Header: req.Header.Clone()})
	r.mu.Unlock()
	resp, err := r.inner.RoundTrip(req)
	if err != nil {
		return nil, errors.Wrap(err, "forward recorded upstream request")
	}
	return resp, nil
}

// sent returns a copy of every recorded request in dispatch order.
func (r *overrideUpstreamRecorder) sent() []overrideUpstreamRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]overrideUpstreamRequest(nil), r.requests...)
}

// overrideEnv is one gateway with the channel under edit, the admin API and a
// recording upstream transport.
type overrideEnv struct {
	*e2eEnv
	admin    *gin.Engine
	probe    *gin.Engine
	recorder *overrideUpstreamRecorder
	// probed is the relay config the distributor resolved on the last probe.
	probed model.ChannelConfig
}

// loadOverrideCases reads the shared contract fixture. Parameters: t owns
// assertions. Returns: every case in file order.
func loadOverrideCases(t *testing.T) []overrideCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(overrideCasesPath))
	require.NoError(t, err)
	var fixture struct {
		Cases []overrideCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.NotEmpty(t, fixture.Cases, "the contract fixture must list cases")
	return fixture.Cases
}

// servedOverrideMember returns the override member of a served config as an
// editor reads it with a plain JSON parse (exact key, no case folding): a
// pointer to its string value, or nil when the text is not a JSON object or
// holds no string member under key. Parameters: t owns assertions, served is
// the served config text and key the override key.
func servedOverrideMember(t *testing.T, served, key string) *string {
	t.Helper()
	var members map[string]any
	if json.Unmarshal([]byte(served), &members) != nil {
		return nil // an editor falls back to its default config for malformed text.
	}
	value, ok := members[key]
	if !ok {
		return nil
	}
	text, ok := value.(string)
	require.True(t, ok, "a served override must be a string; config=%s", served)
	return &text
}

// editorDisplayed applies the editors' display rule to a served channel: a
// non-empty override member wins, otherwise the legacy `other` value shows.
// Parameters: t owns assertions, other and served are the served values and key
// the override key. Returns: the displayed value.
func editorDisplayed(t *testing.T, other, served, key string) string {
	t.Helper()
	if override := servedOverrideMember(t, served, key); override != nil && *override != "" {
		return *override
	}
	return other
}

// payloadConfigJSON renders the config one editor save sends: the override
// member under the canonical key (omitted when override is nil), then the kept
// custom header. Parameters: t owns assertions, key is the override key and
// override its value. Returns: JSON without repeated keys.
func payloadConfigJSON(t *testing.T, key string, override *string) string {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteByte('{')
	if override != nil {
		name, err := json.Marshal(key)
		require.NoError(t, err)
		value, err := json.Marshal(*override)
		require.NoError(t, err)
		buf.Write(name)
		buf.WriteByte(':')
		buf.Write(value)
		buf.WriteByte(',')
	}
	headers, err := json.Marshal(map[string]string{overrideKeptHeader: "kept"})
	require.NoError(t, err)
	buf.WriteString(`"custom_headers":`)
	buf.Write(headers)
	buf.WriteByte('}')
	return buf.String()
}

// decodedChannelConfig decodes raw as the relay does (LoadConfig), keeping the
// partial value encoding/json leaves behind a kind mismatch. Parameters: raw is
// config text. Returns: the decoded configuration and whether decoding failed.
func decodedChannelConfig(raw string) (model.ChannelConfig, bool) {
	cfg, err := (&model.Channel{Config: raw}).LoadConfig()
	return cfg, err != nil
}

// overrideSpellingCount counts the top-level members of raw that encoding/json
// decodes into the override field key (a case-insensitive match), repeated keys
// included. Parameters: t owns assertions, raw is config text and key the
// override key. Returns: the count, 0 for text that is not a JSON object.
func overrideSpellingCount(t *testing.T, raw, key string) int {
	t.Helper()
	if !json.Valid([]byte(raw)) {
		return 0
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return 0
	}
	count := 0
	for dec.More() {
		token, err := dec.Token()
		require.NoError(t, err)
		var value json.RawMessage
		require.NoError(t, dec.Decode(&value))
		if name, ok := token.(string); ok && strings.EqualFold(name, key) {
			count++
		}
	}
	return count
}

// newOverrideEnv stores the channel of tc as stored and mounts the admin API, a
// distributor probe and the relay on one ledger. Parameters: t owns cleanup, tc
// names the channel type and stored is its persisted `other` and raw config.
// Returns: the env.
func newOverrideEnv(t *testing.T, tc overrideCase, stored overrideStored) *overrideEnv {
	t.Helper()
	provider := overrideProviders[tc.Type]
	env := &overrideEnv{e2eEnv: newE2EEnv(t, func(call e2eCall) e2eReply {
		if call.Path == overrideAliPath {
			return e2eReply{Body: `{"output":{"choices":[{"index":0,"message":{"role":"assistant","content":"ack"},"finish_reason":"stop"}]},` +
				`"usage":{"input_tokens":12,"output_tokens":3,"total_tokens":15},"request_id":"e2e-ali"}`}
		}
		return e2eSuccess(call, provider.modelName, "", e2eUsage{Input: 12, Output: 3})
	})}
	// newE2EEnv's cleanup restores the client it found, so no extra cleanup is needed.
	base := *client.HTTPClient
	env.recorder = &overrideUpstreamRecorder{inner: base.Transport}
	base.Transport = env.recorder
	client.HTTPClient = &base

	other, baseURL, priority := stored.Other, provider.baseURL, int64(0)
	row := &model.Channel{Id: overrideChannelID, UUID: uuid.NewString(), Type: tc.Type, Status: model.ChannelStatusEnabled,
		Name: "override-" + tc.Name, Models: provider.modelName, Group: "default", BaseURL: &baseURL, Key: overrideChannelKey(tc.Type),
		Priority: &priority, Other: &other, Config: stored.Config}
	// The row is seeded directly so it keeps legacy text no channel write stores today.
	require.NoError(t, model.DB.Create(row).Error)
	require.NoError(t, row.AddAbilities())
	require.NoError(t, model.DB.Create(&model.User{Id: overrideAdminID, UUID: uuid.NewString(), Username: "e2e-override-admin",
		Password: "unused-test-password", AccessToken: overrideAdminToken, AffCode: "e2e-override-aff", Role: model.RoleRootUser, Status: model.UserStatusEnabled, Group: "default"}).Error)

	env.admin = gin.New()
	env.admin.Use(func(c *gin.Context) {
		gmw.SetLogger(c, logger.Logger)
		c.Next()
	})
	env.admin.Use(sessions.Sessions("e2e-override", cookie.NewStore([]byte("e2e-override-cookie-signing-secret!"))))
	SetApiRouter(env.admin)

	// The probe runs the shipped token auth and distributor, then records the
	// relay config the adaptor would read, without dialing the provider.
	env.probe = gin.New()
	env.probe.Use(func(c *gin.Context) {
		gmw.SetLogger(c, logger.Logger)
		c.Next()
	})
	env.probe.Use(middleware.RequestId())
	env.probe.POST("/v1/chat/completions", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) {
		env.probed = meta.GetByContext(c).Config
		c.Status(http.StatusNoContent)
	})
	return env
}

// overrideChannelKey returns a well-formed fixture credential for a type.
func overrideChannelKey(channelType int) string {
	if channelType == channeltype.Xunfei {
		return "e2e-app|e2e-secret|e2e-key"
	}
	return fmt.Sprintf("e2e-override-%d", channelType)
}

// storedRow reads the channel under edit straight from the database.
// Parameters: t owns assertions. Returns: the row.
func (e *overrideEnv) storedRow(t *testing.T) model.Channel {
	t.Helper()
	var stored model.Channel
	require.NoError(t, model.DB.Where("id = ?", overrideChannelID).Take(&stored).Error)
	return stored
}

// served loads the channel under edit through GET /api/channel/:id exactly as
// the editors do. Parameters: t owns assertions. Returns: the served `other`
// value and config text.
func (e *overrideEnv) served(t *testing.T) overrideStored {
	t.Helper()
	body := e.adminRequest(t, http.MethodGet, "/api/channel/"+e.storedRow(t).UUID, nil)
	var response struct {
		Data struct {
			Other  *string `json:"other"`
			Config *string `json:"config"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &response), string(body))
	require.NotNil(t, response.Data.Other, "the response must carry other; body=%s", body)
	require.NotNil(t, response.Data.Config, "the response must carry config; body=%s", body)
	return overrideStored{Other: *response.Data.Other, Config: *response.Data.Config}
}

// listed returns the config text a channel listing route serves for the
// channel under edit, so every admin read serves one form of the same row.
// Parameters: t owns assertions and path is the list or search route with its
// query. Returns: the served config text.
func (e *overrideEnv) listed(t *testing.T, path string) string {
	t.Helper()
	stored := e.storedRow(t)
	body := e.adminRequest(t, http.MethodGet, path, nil)
	var response struct {
		Data []struct {
			UUID   string  `json:"uuid"`
			Config *string `json:"config"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &response), string(body))
	for _, row := range response.Data {
		if row.UUID == stored.UUID {
			require.NotNil(t, row.Config, "the listed row must carry config; body=%s", body)
			return *row.Config
		}
	}
	require.Failf(t, "channel not listed", "path %s body %s", path, body)
	return ""
}

// save submits one editor save through PUT /api/channel/: the new `other`, the
// config text, a renamed channel and no key (an empty key keeps the stored
// secret). Parameters: t owns assertions, tc names the channel, other and
// config are the submitted values. Returns: the persisted channel row.
func (e *overrideEnv) save(t *testing.T, tc overrideCase, other, config string) model.Channel {
	t.Helper()
	stored := e.storedRow(t)
	e.adminRequest(t, http.MethodPut, "/api/channel/", map[string]any{
		"uuid": stored.UUID, "name": "override-saved", "type": tc.Type, "base_url": stored.GetBaseURL(), "models": stored.Models,
		"group": "default", "other": other, "config": config,
	})
	return e.storedRow(t)
}

// requirePersisted asserts the saved row holds the submitted values: the same
// `other`, the submitted config byte for byte (it repeats no key, so the
// backend must not rewrite it), the unrelated config key and the stored key.
// Parameters: t owns assertions, tc names the channel, other and config are
// the submitted values and saved the read-back row.
func requirePersisted(t *testing.T, tc overrideCase, other, config string, saved model.Channel) {
	t.Helper()
	require.Equal(t, "override-saved", saved.Name, "the save must be applied")
	require.Equal(t, overrideChannelKey(tc.Type), saved.Key, "an omitted key keeps the stored secret")
	require.NotNil(t, saved.Other, "other must be persisted")
	require.Equal(t, other, *saved.Other, "persisted other")
	require.Equal(t, config, saved.Config, "a config that repeats no key is stored byte for byte")
	var cfg map[string]any
	require.NoError(t, json.Unmarshal([]byte(saved.Config), &cfg), "persisted config=%s", saved.Config)
	require.Equal(t, map[string]any{overrideKeptHeader: "kept"}, cfg["custom_headers"], "unrelated config keys must survive the save")
}

// requireEffective drives the persisted channel through the distributor and,
// for HTTP providers, a real relay, asserting the provider uses effective and
// receives the custom header the stored config decodes to. A config the relay
// cannot decode resolves effective in the distributor, but the relay refuses
// the request before any provider call. Parameters: t owns assertions, tc
// names the channel, config is the stored config text and effective the value
// the relay must use.
func (e *overrideEnv) requireEffective(t *testing.T, tc overrideCase, config, effective string) {
	t.Helper()
	provider := overrideProviders[tc.Type]
	decoded, malformed := decodedChannelConfig(config)
	kept := decoded.CustomHeaders[overrideKeptHeader]
	body := `{"model":"` + provider.modelName + `","messages":[{"role":"user","content":"hello"}],"max_tokens":` + fmt.Sprint(e2eMaxTokens) + `}`

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-"+e.key)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.probe.ServeHTTP(w, req)
	require.Equal(t, http.StatusNoContent, w.Code, "the distributor must select the saved channel; body=%s", w.Body.String())
	resolved := map[string]string{"api_version": e.probed.APIVersion, "library_id": e.probed.LibraryID, "plugin": e.probed.Plugin}
	require.Equal(t, effective, resolved[provider.key], "resolved relay config.%s", provider.key)
	require.Equal(t, kept, e.probed.CustomHeaders[overrideKeptHeader], "unrelated config keys reach the relay")
	if !provider.httpRelay {
		return
	}

	callsBefore, sentBefore := len(e.upstream.callsFor(overrideChannelKey(tc.Type))), len(e.recorder.sent())
	res := e.post(t, "/v1/chat/completions", body)
	if malformed {
		require.GreaterOrEqual(t, res.Code, http.StatusBadRequest, "a config the relay cannot decode is refused; body=%s", res.Body)
		require.Len(t, e.recorder.sent(), sentBefore, "a refused request never reaches the provider")
		return
	}
	require.Equal(t, http.StatusOK, res.Code, res.Body)
	calls := e.upstream.callsFor(overrideChannelKey(tc.Type))
	require.Len(t, calls, callsBefore+1, "the saved channel serves the request exactly once")
	call := calls[len(calls)-1]
	require.Equal(t, provider.path, call.Path)
	sent := e.recorder.sent()
	require.Len(t, sent, sentBefore+1, "exactly one provider request is dispatched")
	last := sent[len(sent)-1]
	if kept == "" {
		require.Empty(t, last.Header.Values(overrideKeptHeader), "a header the config does not decode is not sent")
	} else {
		require.Equal(t, []string{kept}, last.Header.Values(overrideKeptHeader), "the kept custom header reaches the provider")
	}
	provider.observe(t, last, call, effective)
}

// requireFixtureCase checks that a fixture case follows the contract rules
// before it is exercised: the served config holds at most one spelling of the
// override key, `displayed` follows the editors' plain reading of it, and the
// payload follows the save rule. Parameters: t owns assertions and tc is the case.
func requireFixtureCase(t *testing.T, tc overrideCase) {
	t.Helper()
	provider, ok := overrideProviders[tc.Type]
	require.True(t, ok, "fixture type %d has no provider surface", tc.Type)
	require.Equal(t, provider.key, tc.OverrideKey, "the fixture override key must match the distributor rule")
	require.LessOrEqual(t, overrideSpellingCount(t, tc.ServedConfig, tc.OverrideKey), 1, "a served config spells the override key at most once")
	require.Equal(t, tc.Displayed, editorDisplayed(t, tc.Stored.Other, tc.ServedConfig, tc.OverrideKey), "displayed follows the served config")
	servedOverride := servedOverrideMember(t, tc.ServedConfig, tc.OverrideKey)
	switch {
	case tc.Edit == nil:
		require.Equal(t, tc.Stored.Other, tc.Payload.Other, "an unrelated save must leave other untouched")
		require.Equal(t, servedOverride, tc.Payload.Override, "an unrelated save resends the served override")
	case servedOverride != nil && *servedOverride != "":
		require.Equal(t, *tc.Edit, tc.Payload.Other, "an explicit edit writes other")
		if *tc.Edit == "" {
			require.Nil(t, tc.Payload.Override, "clearing the field removes the override")
		} else {
			require.Equal(t, tc.Edit, tc.Payload.Override, "an explicit edit replaces the override")
		}
	default:
		require.Equal(t, *tc.Edit, tc.Payload.Other, "an explicit edit writes other")
		require.Equal(t, servedOverride, tc.Payload.Override, "an edit never creates an override")
	}
	if override := tc.Payload.Override; override != nil && *override != "" {
		require.Equal(t, *override, tc.Effective, "effective must follow distributor precedence")
	} else {
		require.Equal(t, tc.Payload.Other, tc.Effective, "effective must follow distributor precedence")
	}
}

// TestE2EChannelOtherOverrideContract proves the backend half of the shared
// editor contract for every fixture case, end to end: the raw stored text is
// served canonically by GET /api/channel/:id without rewriting the row, the
// served text decodes to the configuration the relay uses and displays what
// the relay uses under a plain JSON reading, the editor payload is stored byte
// for byte through the shipped admin API, and the relay (distributor plus the
// real provider request) uses the effective value. The pre-fix subtests pin
// the reviewers' bugs at the backend boundary: an editor that edits only
// `other` while a conflicting override is stored, or that clears only the
// exact lowercase key of raw text holding another spelling, leaves the
// provider on a stale override.
func TestE2EChannelOtherOverrideContract(t *testing.T) {
	cases := loadOverrideCases(t)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			requireFixtureCase(t, tc)
			env := newOverrideEnv(t, tc, tc.Stored)

			served := env.served(t)
			require.Equal(t, tc.Stored.Other, served.Other, "the served other")
			require.Equal(t, tc.ServedConfig, served.Config, "GET serves the canonical config")
			require.Equal(t, tc.ServedConfig, env.listed(t, "/api/channel/?p=0&size=10"), "the channel list serves the canonical config")
			require.Equal(t, tc.ServedConfig, env.listed(t, "/api/channel/search?keyword="+url.QueryEscape(env.storedRow(t).Name)),
				"channel search serves the canonical config")
			require.Equal(t, tc.Stored.Config, env.storedRow(t).Config, "a read never rewrites the stored row")
			storedCfg, storedFailed := decodedChannelConfig(tc.Stored.Config)
			servedCfg, servedFailed := decodedChannelConfig(served.Config)
			require.Equal(t, storedCfg, servedCfg, "the served config decodes to what the relay uses")
			if !storedFailed {
				require.False(t, servedFailed, "a decodable stored config is served decodable")
			}
			// Baseline: before the save the relay uses what the editor displays.
			env.requireEffective(t, tc, tc.Stored.Config, tc.Displayed)

			payload := payloadConfigJSON(t, tc.OverrideKey, tc.Payload.Override)
			saved := env.save(t, tc, tc.Payload.Other, payload)
			requirePersisted(t, tc, tc.Payload.Other, payload, saved)
			env.requireEffective(t, tc, payload, tc.Effective)
		})
	}

	t.Run("pre_fix_editor_payload_keeps_stale_override", func(t *testing.T) {
		conflict := overrideCaseNamed(t, cases, "azure_conflict_edit")
		require.NotNil(t, conflict.Edit)
		stored := servedOverrideMember(t, conflict.ServedConfig, conflict.OverrideKey)
		require.NotNil(t, stored)
		require.NotEqual(t, *conflict.Edit, *stored, "the case must conflict to show the edit is ignored")
		// The pre-fix editors wrote only `other` and round-tripped config, so
		// the stored override keeps winning and the typed value never applies.
		env := newOverrideEnv(t, conflict, conflict.Stored)
		staleConfig := payloadConfigJSON(t, conflict.OverrideKey, stored)
		saved := env.save(t, conflict, *conflict.Edit, staleConfig)
		requirePersisted(t, conflict, *conflict.Edit, staleConfig, saved)
		env.requireEffective(t, conflict, staleConfig, *stored)
	})

	t.Run("pre_fix_exact_key_clear_keeps_shadowed_spelling", func(t *testing.T) {
		cleared := overrideCaseNamed(t, cases, "ali_shadowed_spelling_cleared")
		require.Equal(t, 2, overrideSpellingCount(t, cleared.Stored.Config, cleared.OverrideKey), "the stored config must keep a shadowed spelling")
		require.Nil(t, cleared.Payload.Override)
		// The pre-fix editors deleted only the exact lowercase key from the raw
		// stored text, so the shadowed spelling survived the clear and the relay
		// applied it.
		staleConfig := `{"PLUGIN":"plugin-stale","custom_headers":{"` + overrideKeptHeader + `":"kept"}}`
		require.Contains(t, cleared.Stored.Config, `"PLUGIN":"plugin-stale"`)
		env := newOverrideEnv(t, cleared, cleared.Stored)
		saved := env.save(t, cleared, "", staleConfig)
		requirePersisted(t, cleared, "", staleConfig, saved)
		env.requireEffective(t, cleared, staleConfig, "plugin-stale")
	})

	// A client that resends a stored config repeating an override key (an older
	// editor, or a direct API call) gets it collapsed into one canonical member
	// holding the relay-effective value, which is what a read serves; the relay
	// result is unchanged.
	for _, tc := range cases {
		if overrideSpellingCount(t, tc.Stored.Config, tc.OverrideKey) < 2 {
			continue
		}
		t.Run("backend_canonicalizes_"+tc.Name, func(t *testing.T) {
			env := newOverrideEnv(t, tc, tc.Stored)
			saved := env.save(t, tc, tc.Stored.Other, tc.Stored.Config)
			require.Equal(t, tc.ServedConfig, saved.Config, "one canonical member at the first spelling's position")
			require.Equal(t, tc.Stored.Other, *saved.Other)
			env.requireEffective(t, tc, saved.Config, tc.Displayed)
		})
	}

	t.Run("backend_canonicalizes_on_create_and_duplicate", func(t *testing.T) {
		tc := overrideCaseNamed(t, cases, "azure_duplicate_spellings_unrelated_save")
		require.Equal(t, 3, overrideSpellingCount(t, tc.Stored.Config, tc.OverrideKey), "the stored config must repeat the override key")
		env := newOverrideEnv(t, tc, tc.Stored)

		// The seeded row predates canonicalization; duplicating it stores a canonical copy.
		stored := env.storedRow(t)
		require.Equal(t, tc.Stored.Config, stored.Config, "the legacy row keeps its repeated keys")
		env.adminRequest(t, http.MethodPost, "/api/channel/"+stored.UUID+"/duplicate", nil)
		var duplicate model.Channel
		require.NoError(t, model.DB.Where("id <> ? AND name <> ?", overrideChannelID, "override-created").Take(&duplicate).Error)
		require.Equal(t, tc.ServedConfig, duplicate.Config, "the duplicate stores the canonical config")

		env.adminRequest(t, http.MethodPost, "/api/channel/", map[string]any{
			"name": "override-created", "type": tc.Type, "key": "e2e-created-key", "base_url": stored.GetBaseURL(),
			"models": stored.Models, "group": "default", "other": tc.Stored.Other, "config": tc.Stored.Config,
		})
		var created model.Channel
		require.NoError(t, model.DB.Where("name = ?", "override-created").Take(&created).Error)
		require.Equal(t, tc.ServedConfig, created.Config, "a created channel stores the canonical config")
	})
}

// overrideCaseNamed returns the fixture case called name. Parameters: t owns
// assertions, cases is the fixture and name the case name. Returns: the case.
func overrideCaseNamed(t *testing.T, cases []overrideCase, name string) overrideCase {
	t.Helper()
	for _, tc := range cases {
		if tc.Name == name {
			return tc
		}
	}
	require.FailNow(t, "the fixture must keep case "+name)
	return overrideCase{}
}

// adminRequest sends one authenticated admin API request and requires success.
// Parameters: t owns assertions, method and path address the route and body,
// when non-nil, is marshaled as the JSON request body. Returns: the response body.
func (e *overrideEnv) adminRequest(t *testing.T, method, path string, body map[string]any) []byte {
	t.Helper()
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+overrideAdminToken)
	w := httptest.NewRecorder()
	e.admin.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"success":true`, w.Body.String())
	return w.Body.Bytes()
}
