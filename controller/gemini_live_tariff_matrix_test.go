package controller

import (
	"cmp"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Laisky/zap/zapcore"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// Raw persisted model_configs entries. Rates are relative to text input:
// vertexLiveTestRates prices them in quota per token.
const (
	liveEntryComplete    = `{"ratio":1,"completion_ratio":3,"audio":{"prompt_ratio":4,"completion_ratio":5},"image":{"prompt_ratio":6}}`
	liveEntryTextAudio   = `{"ratio":1,"completion_ratio":3,"audio":{"prompt_ratio":4,"completion_ratio":5}}`
	liveEntryTextImage   = `{"ratio":1,"completion_ratio":3,"image":{"prompt_ratio":6}}`
	liveEntryTextOnly    = `{"ratio":1,"completion_ratio":3}`
	liveEntryAudioOnly   = `{"ratio":1,"audio":{"prompt_ratio":4,"completion_ratio":5}}`
	liveEntryZeroBase    = `{"ratio":0,"audio":{"prompt_ratio":4,"completion_ratio":5},"image":{"prompt_ratio":6}}`
	liveEntryOmittedBase = `{"audio":{"prompt_ratio":4,"completion_ratio":5},"image":{"prompt_ratio":6}}`
	liveEntryMetadata    = `{"max_tokens":4096}`
	liveTextSetupJSON    = `{"setup":{"generationConfig":{"responseModalities":["TEXT"]}}}`
	liveOperatorModel    = "operator-configured-live-id"
	// liveVertexOperatorAudioModel answers only in audio and has no published
	// Vertex Live tariff, so on Vertex only its channel entry prices it.
	liveVertexOperatorAudioModel = "gemini-3.8-live-extended-thinking"
	liveAdmissionRefusal         = "admission"
)

// liveTariffCase is one row of the Live configuration matrix.
type liveTariffCase struct {
	label, model, entry   string
	vertex, noEntry, free bool
	group                 float64
	// setup is the first client frame; empty selects the default AUDIO setup.
	setup string
	// frames are sent in order; the provider answers the last with receipt.
	frames  []string
	receipt [2]liveModalities
	charge  int64
	// refusal is liveAdmissionRefusal or the reason with which the gateway closes the session
	// instead of forwarding the last frame, or the setup when there is none.
	refusal string
	// upperBound is the basis of a conservative price.
	upperBound string
}

// TestGeminiLiveTariffMatrix drives the production RelayRealtime handler, a
// loopback Gemini Developer or Vertex provider and the SQLite ledger through
// every tariff shape of the PR #638 review: complete, partial (text+audio,
// text+image, text only), inherited from a verified provider catalog,
// conservatively bounded, omitted or zero base prices, invalid prices and no
// price at all. Raw JSON entries keep an omitted ratio distinct from an
// explicit zero. Expected charges come from hand-written rates.
func TestGeminiLiveTariffMatrix(t *testing.T) {
	text := [2]liveModalities{{Text: 100, Audio: 100}, {Text: 100, Audio: 100}}
	textImage := [2]liveModalities{{Text: 100, Image: 100}, {Text: 100, Audio: 100}}
	textOnly := [2]liveModalities{{Text: 100}, {Text: 100}}
	textImageText := [2]liveModalities{{Text: 100, Image: 100}, {Text: 100}}
	inherited := [2]liveModalities{{Text: 200, Audio: 100}, {Text: 100, Audio: 100}}
	inheritedImage := [2]liveModalities{{Text: 200, Image: 100}, {Text: 100, Audio: 100}}
	// The 3.1 catalog publishes no visual price: images bill at its audio input rate.
	bounded31 := developerLive38TestRates
	bounded31.Visual = bounded31.Audio
	// The entry's own multipliers on the inherited $0.75/M base.
	inheritedMultipliers := liveTestRates{Text: 0.375, OutputText: 2.25, Audio: 1.5, OutputAudio: 7.5, Visual: 2.25}
	boundedVertex := vertexLiveTestRates
	boundedVertex.Visual = boundedVertex.Audio
	// A text-output price bounded by audio output.
	boundedOutput := vertexLiveTestRates
	boundedOutput.OutputText = boundedOutput.OutputAudio
	textFrame := liveTextInput("Hello")
	image := liveImageChunkInput(64, 64)
	for _, tc := range []liveTariffCase{
		{label: "vertex_complete", model: "gemini-3.8-live", vertex: true, entry: liveEntryComplete,
			frames: []string{textFrame}, receipt: text, charge: vertexLiveTestRates.charge(1, text)},
		{label: "developer_operator_complete", model: liveOperatorModel, entry: liveEntryComplete,
			frames: []string{textFrame}, receipt: text, charge: 2800},
		{label: "vertex_text_audio_without_image", model: "gemini-3.8-live", vertex: true, entry: liveEntryTextAudio,
			frames: []string{textFrame}, receipt: text, charge: 2800},
		{label: "developer_operator_text_audio_without_image", model: liveOperatorModel, entry: liveEntryTextAudio,
			frames: []string{textFrame}, receipt: text, charge: 2800},
		{label: "vertex_image_at_audio_upper_bound_group_2", model: liveOperatorModel, vertex: true, entry: liveEntryTextAudio, group: 2,
			frames: []string{textFrame, image}, receipt: textImage,
			charge: boundedVertex.charge(2, textImage), upperBound: "visual_input<audio_input"},
		{label: "vertex_text_output_at_audio_upper_bound", model: liveOperatorModel, vertex: true, entry: liveEntryAudioOnly,
			frames: []string{textFrame}, receipt: text,
			charge: boundedOutput.charge(1, text), upperBound: "text_output<audio_output"},
		{label: "vertex_text_image_text_session", model: liveOperatorModel, vertex: true, entry: liveEntryTextImage, setup: liveTextSetupJSON,
			frames: []string{textFrame, image}, receipt: textImageText,
			charge: vertexLiveTestRates.charge(1, textImageText)},
		{label: "vertex_text_image_audio_setup_refused", model: liveOperatorModel, vertex: true, entry: liveEntryTextImage,
			refusal: liveCloseUnpriceable},
		{label: "vertex_text_image_audio_input_refused", model: liveOperatorModel, vertex: true, entry: liveEntryTextImage, setup: liveTextSetupJSON,
			frames: []string{liveAudioInput(1)}, refusal: liveCloseUnpriceable},
		{label: "vertex_text_only_text_session", model: liveOperatorModel, vertex: true, entry: liveEntryTextOnly, setup: liveTextSetupJSON,
			frames: []string{textFrame}, receipt: textOnly, charge: 400},
		{label: "vertex_text_only_image_refused", model: liveOperatorModel, vertex: true, entry: liveEntryTextOnly, setup: liveTextSetupJSON,
			frames: []string{image}, refusal: liveCloseUnpriceable},
		{label: "vertex_text_only_audio_model_refused", model: liveVertexOperatorAudioModel, vertex: true, entry: liveEntryTextOnly, refusal: liveAdmissionRefusal},
		{label: "developer_catalog_metadata_entry_inherits", model: "gemini-3.8-live", entry: liveEntryMetadata,
			frames: []string{textFrame}, receipt: inherited,
			charge: developerLive38TestRates.charge(1, inherited)},
		{label: "developer_catalog_without_entry_inherits", model: "gemini-3.1-flash-live-preview", noEntry: true,
			frames: []string{textFrame}, receipt: inherited,
			charge: developerLive38TestRates.charge(1, inherited)},
		{label: "developer_catalog_metadata_entry_image_upper_bound", model: "gemini-3.1-flash-live-preview", entry: liveEntryMetadata,
			frames: []string{textFrame, image}, receipt: inheritedImage,
			charge: bounded31.charge(1, inheritedImage), upperBound: "visual_input<audio_input"},
		{label: "developer_catalog_omitted_base_inherits", model: "gemini-3.8-live", entry: liveEntryOmittedBase,
			frames: []string{textFrame}, receipt: inherited,
			charge: inheritedMultipliers.charge(1, inherited)},
		{label: "developer_catalog_zero_base_inherits", model: "gemini-3.8-live", entry: liveEntryZeroBase,
			frames: []string{textFrame}, receipt: inherited,
			charge: inheritedMultipliers.charge(1, inherited)},
		{label: "vertex_omitted_base_refused", model: liveVertexOperatorAudioModel, vertex: true, entry: liveEntryOmittedBase, refusal: liveAdmissionRefusal},
		{label: "vertex_zero_base_refused", model: liveVertexOperatorAudioModel, vertex: true, entry: liveEntryZeroBase, refusal: liveAdmissionRefusal},
		{label: "vertex_zero_catalog_model_zero_base_refused", model: "imagen-4.0-generate-001", vertex: true, entry: liveEntryZeroBase, refusal: liveAdmissionRefusal},
		{label: "developer_operator_zero_base_refused", model: liveOperatorModel, entry: liveEntryZeroBase, refusal: liveAdmissionRefusal},
		{label: "vertex_negative_audio_refused", model: "gemini-3.8-live", vertex: true,
			entry: `{"ratio":1,"completion_ratio":3,"audio":{"prompt_ratio":-4,"completion_ratio":5}}`, refusal: liveAdmissionRefusal},
		{label: "vertex_negative_ratio_refused", model: "gemini-3.8-live", vertex: true,
			entry: `{"ratio":-1,"completion_ratio":3,"audio":{"prompt_ratio":4,"completion_ratio":5}}`, refusal: liveAdmissionRefusal},
		{label: "vertex_duration_audio_refused", model: "gemini-3.8-live", vertex: true,
			entry: `{"ratio":1,"completion_ratio":3,"audio":{"prompt_ratio":4,"completion_ratio":5,"usd_per_second":0.01}}`, refusal: liveAdmissionRefusal},
		{label: "vertex_metadata_entry_refused", model: liveVertexOperatorAudioModel, vertex: true, entry: liveEntryMetadata, refusal: liveAdmissionRefusal},
		// A REST model's catalog price is not its Live price on either host.
		{label: "developer_rest_model_metadata_entry_refused", model: "gemini-2.5-flash", entry: liveEntryMetadata, refusal: liveAdmissionRefusal},
		{label: "vertex_rest_model_metadata_entry_refused", model: "gemini-2.5-flash", vertex: true, entry: liveEntryMetadata, refusal: liveAdmissionRefusal},
		{label: "vertex_without_entry_refused", model: liveVertexOperatorAudioModel, vertex: true, noEntry: true, refusal: liveAdmissionRefusal},
		// Vertex publishes these Live tariffs: no entry, a metadata entry and
		// an entry without a base price all bill at them, never free.
		{label: "vertex_catalog_without_entry_inherits", model: "gemini-3.8-live", vertex: true, noEntry: true,
			frames: []string{textFrame, image}, receipt: inheritedImage,
			charge: developerLive38TestRates.charge(1, inheritedImage)},
		{label: "vertex_catalog_metadata_entry_inherits", model: "gemini-live-2.5-flash-native-audio", vertex: true, entry: liveEntryMetadata,
			frames: []string{textFrame, image}, receipt: inheritedImage,
			charge: vertexLive25TestRates.charge(1, inheritedImage)},
		{label: "vertex_catalog_zero_base_inherits", model: "gemini-3.8-live", vertex: true, entry: liveEntryZeroBase,
			frames: []string{textFrame}, receipt: inherited,
			charge: inheritedMultipliers.charge(1, inherited)},
		{label: "developer_operator_without_entry_refused", model: liveOperatorModel, noEntry: true, refusal: liveAdmissionRefusal},
		{label: "vertex_complete_free_group", model: "gemini-3.8-live", vertex: true, entry: liveEntryComplete, free: true,
			frames: []string{textFrame}, receipt: text, charge: 0},
	} {
		t.Run(tc.label, func(t *testing.T) { runLiveTariffCase(t, tc) })
	}
}

// liveCloseUnpriceable is the close reason of work refused for lack of a price.
const liveCloseUnpriceable = "gemini_live_unpriceable_input"

// runLiveTariffCase runs one matrix row end to end and asserts provider traffic, the durable
// ledger and the consume log.
func runLiveTariffCase(t *testing.T, tc liveTariffCase) {
	options := liveBudgetOptions{Balance: 10_000_000, Group: tc.group, Free: tc.free, Model: tc.model, Entry: tc.entry, NoEntry: tc.noEntry, Vertex: tc.vertex}
	if tc.refusal == "" {
		options.Script, options.Final = map[int][]string{len(tc.frames): {liveModalityReceipt(tc.receipt[0], tc.receipt[1])}}, len(tc.frames)
	}
	env := newLiveBudgetEnv(t, options, nil)
	conn, status, body := env.dial()
	if tc.refusal == liveAdmissionRefusal {
		require.Nil(t, conn, "the session must be refused before any provider work")
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, body, "invalid_realtime_pricing")
		env.untouched()
		require.Zero(t, env.dials.Load(), "no provider connection before a price is known")
		return
	}
	require.NotNil(t, conn, body)
	sendLive(t, conn, cmp.Or(tc.setup, `{"setup":{}}`))
	if len(tc.frames) > 0 {
		_, ack, err := conn.ReadMessage()
		require.NoError(t, err)
		require.JSONEq(t, `{"setupComplete":{}}`, string(ack))
		sendLive(t, conn, tc.frames...)
	}
	if tc.refusal != "" {
		require.Equal(t, tc.refusal, awaitClose(conn, 5*time.Second))
		row := env.settled()
		require.Zero(t, row.Quota, "refused work must cost nothing")
		require.Empty(t, env.received(), "no client frame reaches the provider")
		require.EqualValues(t, min(1, len(tc.frames)), env.setups.Load(), "an unpriceable setup never reaches the provider")
		require.Equal(t, true, row.Metadata["realtime_budget_refused_unpriced_modality"])
		entries := env.logs.FilterMessageSnippet("before forwarding").All()
		require.NotEmpty(t, entries, "a pricing refusal is diagnosable")
		for _, entry := range entries {
			require.Equal(t, zapcore.WarnLevel, entry.Level, "a missing operator price is a 4xx-class condition")
			for _, field := range entry.Context {
				require.False(t, strings.Contains(field.String, "live-budget-provider-key"), "logs never carry credentials")
			}
		}
		return
	}
	_, frame, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(frame), "usageMetadata")
	awaitClose(conn, 500*time.Millisecond)
	row := env.settled()
	frames := env.received()
	require.Len(t, frames, len(tc.frames), "exactly the funded client frames reach the provider")
	for i, arrived := range frames {
		require.Equal(t, liveFrameKind([]byte(tc.frames[i])), arrived.Kind)
		if !tc.free {
			require.Positive(t, arrived.UserDebit, "a durable reservation precedes provider work")
			require.Equal(t, arrived.UserDebit, arrived.TokenDebit, "user and token are debited together")
		}
	}
	require.EqualValues(t, tc.charge, row.Quota, "the session settles at the expected tariff and refunds the rest")
	reason, _ := row.Metadata["billing_estimate_reason"].(string)
	if tc.upperBound == "" {
		require.Empty(t, reason, "exact tariffs carry no upper-bound label")
		require.Equal(t, true, row.Metadata["realtime_billing_complete"])
		return
	}
	require.Contains(t, reason, tc.upperBound, "a conservative modality price is labelled with its basis")
	require.Equal(t, true, row.Metadata[model.LogMetadataKeyEstimatedCharge])
	require.Equal(t, "provider_tokens_upper_bound", row.Metadata["billing_source"])
}
