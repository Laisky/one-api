package controller

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// alwaysWindow is a channel time window that is active at every instant.
func alwaysWindow(name string, overlay dbmodel.ModelConfigLocal) dbmodel.TimeWindowLocal {
	return dbmodel.TimeWindowLocal{Name: name, TimeZone: "UTC", Ranges: []dbmodel.ClockRangeLocal{{Start: "00:00", End: "00:00"}}, Overlay: overlay}
}

// responsesReceipt returns an OpenAI Responses body with the usage of u.
// Parameters: model is the echoed model and u the receipt. Returns: JSON.
func responsesReceipt(model string, u displayTokenUsage) string {
	body, err := json.Marshal(map[string]any{"id": "resp-display-parity", "object": "response", "status": "completed", "model": model,
		"output": []any{map[string]any{"type": "message", "id": "msg-display-parity", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": "parity"}}}},
		"usage": map[string]any{"input_tokens": u.prompt, "output_tokens": u.completion, "total_tokens": u.prompt + u.completion,
			"input_tokens_details": map[string]any{"cached_tokens": u.cached}}})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// TestModelsDisplayTokenTariffsMatchRelayCharge drives real Chat Completions,
// Responses-backed chat and Claude Messages requests for every token tariff
// kind and requires the display to quote each settled charge exactly.
func TestModelsDisplayTokenTariffsMatchRelayCharge(t *testing.T) {
	m := ratio.MilliTokensUsd
	small := displayTokenUsage{prompt: 1000, completion: 500}
	cached := displayTokenUsage{prompt: 3000, cached: 1000, completion: 400}
	longContext := displayTokenUsage{prompt: 300_000, cached: 100_000, completion: 2000}
	qwenLong := displayTokenUsage{prompt: 140_000, cached: 20_000, completion: 1000}
	compatible, bailian, openaiType := channeltype.OpenAICompatible, channeltype.AliBailian, channeltype.OpenAI
	for _, tc := range []struct {
		name string
		tc   displayParityCase
		u    displayTokenUsage
	}{
		{name: "flat_entry", u: small, tc: chatParityCase(compatible, "parity-flat", nil,
			map[string]dbmodel.ModelConfigLocal{"parity-flat": {Ratio: 3 * m, CompletionRatio: 4}}, "parity-flat", small)},
		{name: "provider_flat", u: small, tc: chatParityCase(channeltype.Mistral, "mistral-small-latest", nil, nil, "mistral-small-latest", small)},
		{name: "global_only_model", u: small, tc: chatParityCase(compatible, "gpt-4o-mini", nil, nil, "gpt-4o-mini", small)},
		{name: "global_only_on_foreign_provider", u: small, tc: chatParityCase(channeltype.Mistral, "gpt-4o-mini", nil, nil, "gpt-4o-mini", small)},
		{name: "global_only_metadata_entry", u: small, tc: chatParityCase(channeltype.Mistral, "gpt-4o-mini", nil,
			map[string]dbmodel.ModelConfigLocal{"gpt-4o-mini": {MaxTokens: 4096}}, "gpt-4o-mini", small)},
		{name: "unknown_model_default", u: small, tc: chatParityCase(compatible, "parity-unknown", nil, nil, "parity-unknown", small)},
		{name: "legacy_scalar_override", u: small, tc: chatParityCase(channeltype.Mistral, "mistral-small-latest", nil,
			map[string]dbmodel.ModelConfigLocal{"mistral-small-latest": {Ratio: 6 * m}}, "mistral-small-latest", small)},
		{name: "entry_tiers_cached", u: cached, tc: chatParityCase(compatible, "parity-tiers", nil,
			map[string]dbmodel.ModelConfigLocal{"parity-tiers": {Ratio: 2 * m, CompletionRatio: 2, CachedInputRatio: 0.5 * m,
				Tiers: []dbmodel.ModelRatioTierLocal{{Ratio: 4 * m, CompletionRatio: 3, InputTokenThreshold: 2000}}}}, "parity-tiers", cached)},
		{name: "provider_tiers_cached", u: qwenLong, tc: withUpstream(chatParityCase(bailian, "qwen3-max", nil, nil, "qwen3-max", qwenLong), "/compatible-mode/v1/chat/completions")},
		{name: "inherited_tiers", u: qwenLong, tc: withUpstream(chatParityCase(bailian, "qwen3-max", nil,
			map[string]dbmodel.ModelConfigLocal{"qwen3-max": {MaxTokens: 4096}}, "qwen3-max", qwenLong), "/compatible-mode/v1/chat/completions")},
		{name: "inherited_tiers_entry_cache", u: qwenLong, tc: withUpstream(chatParityCase(bailian, "qwen3-max", nil,
			map[string]dbmodel.ModelConfigLocal{"qwen3-max": {CachedInputRatio: 0.1 * m, CompletionRatio: 5}}, "qwen3-max", qwenLong), "/compatible-mode/v1/chat/completions")},
		{name: "responses_provider_tiers", u: longContext, tc: responsesParityCase(openaiType, "gpt-5.5-pro", nil, "gpt-5.5-pro", longContext)},
		{name: "responses_inherited_tiers", u: longContext, tc: responsesParityCase(openaiType, "gpt-5.5-pro",
			map[string]dbmodel.ModelConfigLocal{"gpt-5.5-pro": {MaxTokens: 4096}}, "gpt-5.5-pro", longContext)},
		{name: "responses_provider_cached", u: cached, tc: responsesParityCase(openaiType, "gpt-4o", nil, "gpt-4o", cached)},
		{name: "responses_entry_without_cache_price", u: cached, tc: responsesParityCase(openaiType, "gpt-4o",
			map[string]dbmodel.ModelConfigLocal{"gpt-4o": {Ratio: 3 * m, CompletionRatio: 4}}, "gpt-4o", cached)},
		{name: "entry_window", u: cached, tc: chatParityCase(compatible, "parity-window", nil,
			map[string]dbmodel.ModelConfigLocal{"parity-window": {Ratio: 2 * m, CompletionRatio: 2,
				TimeWindows: []dbmodel.TimeWindowLocal{alwaysWindow("always", dbmodel.ModelConfigLocal{Ratio: 5 * m, CompletionRatio: 3, CachedInputRatio: 1 * m})}}},
			"parity-window", cached)},
		{name: "provider_windows", u: cached, tc: withUpstream(chatParityCase(bailian, "deepseek-v4.1-flash-1017", nil, nil, "deepseek-v4.1-flash-1017", cached), "/compatible-mode/v1/chat/completions")},
		{name: "inherited_windows", u: cached, tc: withUpstream(chatParityCase(bailian, "deepseek-v4.1-flash-1017", nil,
			map[string]dbmodel.ModelConfigLocal{"deepseek-v4.1-flash-1017": {MaxTokens: 4096}}, "deepseek-v4.1-flash-1017", cached), "/compatible-mode/v1/chat/completions")},
		{name: "inherited_windows_entry_cache", u: cached, tc: withUpstream(chatParityCase(bailian, "deepseek-v4.1-flash-1017", nil,
			map[string]dbmodel.ModelConfigLocal{"deepseek-v4.1-flash-1017": {CachedInputRatio: 0.05 * ratio.MilliTokensRmb}}, "deepseek-v4.1-flash-1017", cached), "/compatible-mode/v1/chat/completions")},
		{name: "audio_capable_provider_cached", u: cached, tc: withUpstream(chatParityCase(channeltype.GeminiOpenAICompatible, "gemini-2.5-flash", nil, nil,
			"gemini-2.5-flash", cached), "/chat/completions")},
		{name: "audio_capable_metadata_entry_cached", u: cached, tc: withUpstream(chatParityCase(channeltype.GeminiOpenAICompatible, "gemini-2.5-flash", nil,
			map[string]dbmodel.ModelConfigLocal{"gemini-2.5-flash": {MaxTokens: 4096}}, "gemini-2.5-flash", cached), "/chat/completions")},
		{name: "alias_to_provider_model", u: small, tc: chatParityCase(channeltype.Mistral, "parity-alias", map[string]string{"parity-alias": "mistral-small-latest"},
			map[string]dbmodel.ModelConfigLocal{"parity-alias": {Ratio: 9 * m, CompletionRatio: 9}}, "parity-alias", small)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, tc.tc)
			requireDisplayParitySettled(t, res)
			require.Equal(t, res.charge, displayedTokenQuote(res.display, tc.u),
				"display must quote the relay charge (input %.6f cached %.6f output %.6f tiers %d active %q)",
				res.display.InputPrice, res.display.CachedInputPrice, res.display.OutputPrice, len(res.display.Tiers), res.display.ActiveTimeWindow)
		})
	}
}

// withUpstream returns tc with another provider path.
// Parameters: tc is the case and path the provider path. Returns: the case.
func withUpstream(tc displayParityCase, path string) displayParityCase {
	tc.upstreamPath = path
	return tc
}

// responsesParityCase builds a Chat Completions case on a native OpenAI
// channel, which the relay sends to the provider's Responses API.
// Parameters: models and configs describe the channel, clientModel the
// requested model and u the provider receipt. Returns: the case.
func responsesParityCase(channelType int, models string, configs map[string]dbmodel.ModelConfigLocal, clientModel string, u displayTokenUsage) displayParityCase {
	tc := chatParityCase(channelType, models, nil, configs, clientModel, u)
	tc.baseURL, tc.upstreamPath = "https://api.openai.com", "/v1/responses"
	tc.respond = jsonUpstream(responsesReceipt(clientModel, u))
	return tc
}

// TestModelsDisplayCacheWritesMatchRelayCharge drives a real Claude Messages
// request whose receipt reads and writes the prompt cache, and requires the
// displayed cache-read and cache-write prices to quote the settled charge.
func TestModelsDisplayCacheWritesMatchRelayCharge(t *testing.T) {
	m := ratio.MilliTokensUsd
	const name = "claude-sonnet-4-5"
	receipt := `{"id":"msg_parity","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"parity"}],` +
		`"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":3000,` +
		`"cache_creation_input_tokens":2000,"cache_creation":{"ephemeral_5m_input_tokens":1500,"ephemeral_1h_input_tokens":500}}}`
	u := displayTokenUsage{prompt: 6000, cached: 3000, completion: 200, write5m: 1500, write1h: 500}
	for _, tc := range []struct {
		name    string
		configs map[string]dbmodel.ModelConfigLocal
	}{
		{name: "provider_cache_prices"},
		{name: "entry_cache_prices", configs: map[string]dbmodel.ModelConfigLocal{name: {Ratio: 2 * m, CompletionRatio: 5,
			CachedInputRatio: 0.2 * m, CacheWrite5mRatio: 2.5 * m, CacheWrite1hRatio: 4 * m}}},
		{name: "metadata_entry", configs: map[string]dbmodel.ModelConfigLocal{name: {MaxTokens: 4096}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, displayParityCase{channelType: channeltype.Anthropic, models: name, configs: tc.configs, clientModel: name,
				path: "/v1/messages", upstreamPath: "/v1/messages", respond: jsonUpstream(receipt),
				body: `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"display parity"}]}`})
			requireDisplayParitySettled(t, res)
			require.Equal(t, res.charge, displayedTokenQuote(res.display, u),
				"display must quote the relay charge (input %.4f cached %.4f write5m %.4f write1h %.4f output %.4f)", res.display.InputPrice,
				res.display.CachedInputPrice, res.display.CacheWrite5mPrice, res.display.CacheWrite1hPrice, res.display.OutputPrice)
		})
	}
}

// TestModelsDisplayEmbeddingMatchesRelayCharge drives a real multimodal
// embedding request and requires the displayed modality prices to quote it.
func TestModelsDisplayEmbeddingMatchesRelayCharge(t *testing.T) {
	m := ratio.MilliTokensUsd
	const name = "parity-embedding"
	receipt := `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"parity-embedding",` +
		`"usage":{"prompt_tokens":3000,"total_tokens":3000,"prompt_tokens_details":{"text_tokens":1000,"image_tokens":2000}}}`
	for _, tc := range []struct {
		name  string
		local dbmodel.ModelConfigLocal
	}{
		{name: "entry_block", local: dbmodel.ModelConfigLocal{Ratio: 1 * m, Embedding: &dbmodel.EmbeddingPricingLocal{TextTokenRatio: 1 * m, ImageTokenRatio: 6 * m}}},
		{name: "entry_window_block", local: dbmodel.ModelConfigLocal{Ratio: 1 * m, Embedding: &dbmodel.EmbeddingPricingLocal{ImageTokenRatio: 6 * m},
			TimeWindows: []dbmodel.TimeWindowLocal{alwaysWindow("always", dbmodel.ModelConfigLocal{Ratio: 2 * m, Embedding: &dbmodel.EmbeddingPricingLocal{ImageTokenRatio: 3 * m}})}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, displayParityCase{channelType: channeltype.OpenAICompatible, models: name,
				configs: map[string]dbmodel.ModelConfigLocal{name: tc.local}, clientModel: name, path: "/v1/embeddings", upstreamPath: "/v1/embeddings",
				body: `{"model":"parity-embedding","input":"display parity"}`, respond: jsonUpstream(receipt)})
			requireDisplayParitySettled(t, res)
			shown, input := displayedEmbeddingPrices(res.display, 3000)
			require.EqualValues(t, res.charge, int64(math.Ceil(displayedEmbeddingQuote(shown, input, 1000, 2000, 0)-1e-9)),
				"display must quote the relay charge")
		})
	}
}

// displayedImageQuote prices n images from the displayed image tariff at the
// requested size and quality. Parameters: info is the displayed entry, size
// and quality the request and n the image count. Returns: the quota.
func displayedImageQuote(info ModelDisplayInfo, size, quality string, n int) int64 {
	shown := info.ImagePricing
	for _, window := range info.TimeWindows {
		if info.ActiveTimeWindow == "" || window.Name != info.ActiveTimeWindow || window.Overlay.ImagePricing == nil {
			continue
		}
		// Billing merges the active window's sparse image overlay.
		merged, overlay := *shown, window.Overlay.ImagePricing
		merged.PricePerImageUsd = cmpOr(overlay.PricePerImageUsd, merged.PricePerImageUsd)
		merged.SizeMultipliers = maps.Clone(merged.SizeMultipliers)
		if merged.SizeMultipliers == nil {
			merged.SizeMultipliers = map[string]float64{}
		}
		maps.Copy(merged.SizeMultipliers, overlay.SizeMultipliers)
		shown = &merged
	}
	multiplier := 1.0
	if bySize, ok := shown.QualitySizeMultipliers[quality]; ok && bySize[size] != 0 {
		multiplier = bySize[size]
	} else if bySize, ok := shown.QualitySizeMultipliers["default"]; ok && bySize[size] != 0 {
		multiplier = bySize[size]
	} else {
		multiplier = cmpOr(shown.SizeMultipliers[size], 1) * cmpOr(shown.QualityMultipliers[quality], 1)
	}
	return int64(math.Ceil(shown.PricePerImageUsd*multiplier*float64(n)*ratio.QuotaPerUsd - 1e-9))
}

// TestModelsDisplayMediaTariffsMatchRelayCharge drives real image, speech,
// video, per-call and per-page requests and requires the displayed unit
// tariff to quote each settled charge.
func TestModelsDisplayMediaTariffsMatchRelayCharge(t *testing.T) {
	m := ratio.MilliTokensUsd
	const speech = "display parity speech"
	chars := utf8.RuneCountInString(speech)
	mistralAudio := `{"audio_data":"` + base64.StdEncoding.EncodeToString([]byte("RIFF-parity")) + `"}`
	imageReceipt := `{"created":1,"data":[{"url":"https://image.fixture.invalid/render.png"}]}`
	zaiTask := `{"id":"parity-job","task_status":"PROCESSING","request_id":"provider-request"}`
	ocrReceipt := `{"id":"ocr-parity","created":1,"model":"glm-ocr","md_results":"# Parity","layout_details":[[{"index":1,"label":"text"}]],` +
		`"data_info":{"num_pages":3},"usage":{"prompt_tokens":80,"completion_tokens":150,"total_tokens":230}}`
	ocrBody := `{"model":"glm-ocr","file":"https://example.com/parity.pdf","start_page_id":1,"end_page_id":3}`
	zaiBase := "https://display-parity.invalid/api/paas/v4"
	speechQuote := func(info ModelDisplayInfo) int64 {
		if a := info.AudioPricing; a != nil && a.InputUnit == "characters" && a.InputPriceQuantity > 0 {
			return int64(math.Ceil(float64(chars)*a.InputPriceUsd/a.InputPriceQuantity*ratio.QuotaPerUsd - 1e-9))
		}
		return int64(math.Ceil(float64(chars)*info.InputPrice*m - 1e-9))
	}
	perCallQuote := func(info ModelDisplayInfo) int64 {
		return int64(math.Ceil(info.PerCallPricing.UsdPerCall*ratio.QuotaPerUsd - 1e-9))
	}
	for _, tc := range []struct {
		name  string
		tc    displayParityCase
		quote func(ModelDisplayInfo) int64
	}{
		{name: "image_provider", quote: func(i ModelDisplayInfo) int64 { return displayedImageQuote(i, "1024x1024", "standard", 1) },
			tc: displayParityCase{channelType: channeltype.OpenAI, baseURL: "https://api.openai.com", models: "dall-e-3", clientModel: "dall-e-3",
				path: "/v1/images/generations", upstreamPath: "/v1/images/generations", respond: jsonUpstream(imageReceipt),
				body: `{"model":"dall-e-3","prompt":"parity","n":1,"size":"1024x1024","quality":"standard"}`}},
		{name: "image_entry_price", quote: func(i ModelDisplayInfo) int64 { return displayedImageQuote(i, "1024x1792", "standard", 1) },
			tc: displayParityCase{channelType: channeltype.OpenAI, baseURL: "https://api.openai.com", models: "dall-e-3", clientModel: "dall-e-3",
				configs: map[string]dbmodel.ModelConfigLocal{"dall-e-3": {Image: &dbmodel.ImagePricingLocal{PricePerImageUsd: 0.05}}},
				path:    "/v1/images/generations", upstreamPath: "/v1/images/generations", respond: jsonUpstream(imageReceipt),
				body: `{"model":"dall-e-3","prompt":"parity","n":1,"size":"1024x1792","quality":"standard"}`}},
		{name: "image_tokens_provider", quote: additiveImageTokenQuote, tc: gptImageTokenCase(nil)},
		{name: "image_tokens_metadata_entry", quote: additiveImageTokenQuote, tc: gptImageTokenCase(&dbmodel.ModelConfigLocal{MaxTokens: 4096})},
		{name: "image_tokens_scalar_entry", quote: additiveImageTokenQuote, tc: gptImageTokenCase(&dbmodel.ModelConfigLocal{Ratio: 1 * m, CompletionRatio: 2})},
		{name: "strict_image_tokens_provider", quote: gptImageTokenQuote, tc: strictImageTokenCase(nil)},
		{name: "strict_image_tokens_metadata_entry", quote: gptImageTokenQuote, tc: strictImageTokenCase(&dbmodel.ModelConfigLocal{MaxTokens: 4096})},
		{name: "strict_image_tokens_scalar_entry", quote: gptImageTokenQuote, tc: strictImageTokenCase(&dbmodel.ModelConfigLocal{Ratio: 1 * m, CompletionRatio: 4})},
		{name: "image_provider_dated_window_metadata_entry", quote: func(i ModelDisplayInfo) int64 { return displayedImageQuote(i, "2048x2048", "standard", 1) },
			tc: xaiImageCase(&dbmodel.ModelConfigLocal{MaxTokens: 4096}, imageReceipt)},
		{name: "image_provider_dated_window_scalar_entry", quote: func(i ModelDisplayInfo) int64 { return displayedImageQuote(i, "2048x2048", "standard", 1) },
			tc: xaiImageCase(&dbmodel.ModelConfigLocal{Ratio: 1 * m, CompletionRatio: 1}, imageReceipt)},
		{name: "speech_token_ratio", quote: speechQuote, tc: displayParityCase{channelType: channeltype.OpenAI, baseURL: "https://api.openai.com",
			models: "tts-1", clientModel: "tts-1", path: "/v1/audio/speech", upstreamPath: "/v1/audio/speech",
			body: `{"model":"tts-1","input":"` + speech + `","voice":"alloy"}`, respond: audioUpstream()}},
		{name: "speech_provider_characters", quote: speechQuote, tc: mistralSpeechCase(nil, mistralAudio, speech)},
		{name: "speech_legacy_scalar", quote: speechQuote, tc: mistralSpeechCase(&dbmodel.ModelConfigLocal{Ratio: 2}, mistralAudio, speech)},
		{name: "speech_operator_characters", quote: speechQuote, tc: mistralSpeechCase(&dbmodel.ModelConfigLocal{
			Audio: &dbmodel.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: 10}}, mistralAudio, speech)},
		{name: "per_call_video_provider", quote: perCallQuote, tc: zaiVideoCase(zaiBase, nil, zaiTask)},
		{name: "per_call_video_metadata_entry", quote: perCallQuote, tc: zaiVideoCase(zaiBase, &dbmodel.ModelConfigLocal{MaxTokens: 123}, zaiTask)},
		{name: "per_call_video_legacy_scalar", quote: perCallQuote, tc: zaiVideoCase(zaiBase, &dbmodel.ModelConfigLocal{Ratio: 35}, zaiTask)},
		{name: "per_call_video_operator", quote: perCallQuote, tc: zaiVideoCase(zaiBase, &dbmodel.ModelConfigLocal{
			PerCall: &dbmodel.PerCallPricingLocal{UsdPerThousandCalls: 20}}, zaiTask)},
		{name: "per_call_ocr", quote: perCallQuote, tc: ocrCase("", dbmodel.ModelConfigLocal{PerCall: &dbmodel.PerCallPricingLocal{UsdPerThousandCalls: 10}}, ocrBody, ocrReceipt)},
		{name: "per_page_ocr", quote: func(i ModelDisplayInfo) int64 {
			return int64(math.Ceil(i.PerPagePricing.UsdPerPage*3*ratio.QuotaPerUsd - 1e-9))
		}, tc: ocrCase("", dbmodel.ModelConfigLocal{PerPage: &dbmodel.PerPagePricingLocal{UsdPerThousandPages: 5}}, ocrBody, ocrReceipt)},
		{name: "video_provider_per_second", quote: videoSecondsQuote(4), tc: openAIVideoCase(nil)},
		{name: "video_entry_per_second", quote: videoSecondsQuote(4), tc: openAIVideoCase(&dbmodel.ModelConfigLocal{
			Video: &dbmodel.VideoPricingLocal{PerSecondUsd: 0.25, BaseResolution: "1280x720"}})},
		{name: "video_scalar_keeps_provider_rate", quote: videoSecondsQuote(4), tc: openAIVideoCase(&dbmodel.ModelConfigLocal{Ratio: 3 * m})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, tc.tc)
			requireDisplayParitySettled(t, res)
			require.Equal(t, res.charge, tc.quote(res.display), "display must quote the relay charge: %s", displayJSON(t, res.display))
		})
	}
}

// displayJSON renders a displayed entry for a failure message.
func displayJSON(t *testing.T, info ModelDisplayInfo) string {
	t.Helper()
	body, err := json.Marshal(info)
	require.NoError(t, err)
	return string(body)
}

// audioUpstream answers a speech request with binary audio.
func audioUpstream() func(r *http.Request) *http.Response {
	return func(r *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"audio/mpeg"}},
			Body: io.NopCloser(strings.NewReader("ID3-parity")), Request: r}
	}
}

// mistralSpeechCase builds a Mistral text-to-speech case.
// Parameters: local is the optional channel entry, receipt the provider body
// and text the input. Returns: the case.
func mistralSpeechCase(local *dbmodel.ModelConfigLocal, receipt, text string) displayParityCase {
	const name = "voxtral-mini-tts-2603"
	tc := displayParityCase{channelType: channeltype.Mistral, models: name, clientModel: name, path: "/v1/audio/speech",
		upstreamPath: "/v1/audio/speech", body: `{"model":"` + name + `","input":"` + text + `","voice":"alloy"}`, respond: jsonUpstream(receipt)}
	if local != nil {
		tc.configs = map[string]dbmodel.ModelConfigLocal{name: *local}
	}
	return tc
}

// zaiVideoCase builds a Z.ai per-call video generation case.
// Parameters: base is the channel base URL, local the optional channel entry
// and receipt the provider task. Returns: the case.
func zaiVideoCase(base string, local *dbmodel.ModelConfigLocal, receipt string) displayParityCase {
	const name = "cogvideox-3"
	tc := displayParityCase{channelType: channeltype.Zai, baseURL: base, models: name, clientModel: name, path: "/v1/videos",
		upstreamPath: "/api/paas/v4/videos/generations", body: `{"model":"cogvideox-3","prompt":"Animate this scene.","n":1}`, respond: jsonUpstream(receipt)}
	if local != nil {
		tc.configs = map[string]dbmodel.ModelConfigLocal{name: *local}
	}
	return tc
}

// ocrCase builds a Zhipu layout-parsing case for glm-ocr.
// Parameters: base is the channel base URL, local the channel entry, body the
// client request and receipt the provider body. Returns: the case.
func ocrCase(base string, local dbmodel.ModelConfigLocal, body, receipt string) displayParityCase {
	return displayParityCase{channelType: channeltype.Zhipu, baseURL: base, models: "glm-ocr", clientModel: "glm-ocr",
		configs: map[string]dbmodel.ModelConfigLocal{"glm-ocr": local}, path: "/api/paas/v4/layout_parsing",
		upstreamPath: "/api/paas/v4/layout_parsing", body: body, respond: jsonUpstream(receipt)}
}

// openAIVideoCase builds an OpenAI Videos creation case for sora-2-pro.
// Parameters: local is the optional channel entry. Returns: the case.
func openAIVideoCase(local *dbmodel.ModelConfigLocal) displayParityCase {
	const name = "sora-2-pro"
	tc := displayParityCase{channelType: channeltype.OpenAI, baseURL: "https://api.openai.com", models: name, clientModel: name,
		path: "/v1/videos", upstreamPath: "/v1/videos", body: `{"model":"sora-2-pro","prompt":"parity","seconds":"4"}`,
		respond: jsonUpstream(`{"id":"video_parity","object":"video","model":"sora-2-pro","status":"queued","seconds":"4"}`)}
	if local != nil {
		tc.configs = map[string]dbmodel.ModelConfigLocal{name: *local}
	}
	return tc
}

// videoSecondsQuote prices a clip of seconds at the displayed base-resolution
// per-second tariff. Parameters: seconds is the clip length. Returns: the quote.
func videoSecondsQuote(seconds float64) func(ModelDisplayInfo) int64 {
	return func(info ModelDisplayInfo) int64 {
		if info.VideoPricing == nil {
			panic(fmt.Sprintf("no video pricing displayed: %+v", info))
		}
		return int64(math.Ceil(info.VideoPricing.PerSecondUsd*seconds*ratio.QuotaPerUsd - 1e-9))
	}
}

// xaiImageCase builds an xAI image generation case for a legacy Imagine
// quality slug whose provider tariff changes at a dated window.
// Parameters: local is the optional channel entry and receipt the provider
// body. Returns: the case.
func xaiImageCase(local *dbmodel.ModelConfigLocal, receipt string) displayParityCase {
	const name = "grok-imagine-image-pro"
	tc := displayParityCase{channelType: channeltype.XAI, models: name, clientModel: name, path: "/v1/images/generations",
		upstreamPath: "/v1/images/generations", body: `{"model":"grok-imagine-image-pro","prompt":"parity","n":1,"size":"2048x2048"}`,
		respond: jsonUpstream(receipt)}
	if local != nil {
		tc.configs = map[string]dbmodel.ModelConfigLocal{name: *local}
	}
	return tc
}

// gptImageTokenReceipt is a GPT Image generation receipt with text, cached
// text and output image tokens.
const gptImageTokenReceipt = `{"created":1,"data":[{"b64_json":"cGFyaXR5"}],"usage":{"input_tokens":1000,"output_tokens":2000,"total_tokens":3000,` +
	`"input_tokens_details":{"text_tokens":1000,"image_tokens":0,"cached_tokens":200}}}`

// gptImageTokenQuote prices gptImageTokenReceipt from the displayed token
// prices. Parameters: info is the displayed entry. Returns: the quota.
func gptImageTokenQuote(info ModelDisplayInfo) int64 {
	return displayedTokenQuote(info, displayTokenUsage{prompt: 1000, cached: 200, completion: 2000})
}

// additiveImageTokenQuote prices a gpt-image-2 render at the displayed
// per-image tariff plus gptImageTokenReceipt at the displayed token prices,
// which legacy GPT Image billing adds together. Parameters: info is the
// displayed entry. Returns: the quota.
func additiveImageTokenQuote(info ModelDisplayInfo) int64 {
	return displayedImageQuote(info, "1024x1024", "high", 1) + gptImageTokenQuote(info)
}

// gptImageTokenCase builds a native OpenAI gpt-image-2 generation settled by
// its per-image render price plus its token receipt. Parameters: local is the optional channel entry.
// Returns: the case.
func gptImageTokenCase(local *dbmodel.ModelConfigLocal) displayParityCase {
	return imageTokenCase("gpt-image-2", local)
}

// strictImageTokenCase builds a native OpenAI GPT Image 2.5 generation
// settled by the strict token policy. Parameters: local is the optional
// channel entry. Returns: the case.
func strictImageTokenCase(local *dbmodel.ModelConfigLocal) displayParityCase {
	return imageTokenCase("gpt-image-2.5-flare", local)
}

// imageTokenCase builds a native OpenAI GPT Image generation case.
// Parameters: name is the model and local the optional channel entry.
// Returns: the case.
func imageTokenCase(name string, local *dbmodel.ModelConfigLocal) displayParityCase {
	tc := displayParityCase{channelType: channeltype.OpenAI, baseURL: "https://api.openai.com", models: name, clientModel: name,
		path: "/v1/images/generations", upstreamPath: "/v1/images/generations", respond: jsonUpstream(gptImageTokenReceipt),
		body: `{"model":"` + name + `","prompt":"parity","n":1,"size":"1024x1024","quality":"high"}`}
	if local != nil {
		tc.configs = map[string]dbmodel.ModelConfigLocal{name: *local}
	}
	return tc
}
