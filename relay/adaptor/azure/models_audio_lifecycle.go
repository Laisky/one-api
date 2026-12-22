package azure

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
)

const (
	azureLegacyTTSNotice        = "Microsoft retires Azure OpenAI tts and tts-hd version 001 on 2027-01-20. Azure Speech is a separate API, not a replacement model ID."
	azureTTSSnapshotAliasNotice = "This is an inherited OpenAI snapshot ID, not a published Azure model version. Verify your deployment's actual model; " + azureLegacyTTSNotice
)

// azureAudioLifecycleNotices records the legacy Azure TTS and Whisper entries
// still recognized by the catalog. Exact names matter: the request is routed
// to an operator-chosen deployment whose actual version must be checked.
// Sources:
//   - https://learn.microsoft.com/en-us/azure/foundry/openai/concepts/model-retirement-schedule#azure-openai
//   - https://learn.microsoft.com/en-us/azure/foundry/reference/rest/audio-create-speech
var azureAudioLifecycleNotices = map[string]string{
	"tts-1":                      azureLegacyTTSNotice,
	"tts-1-1106":                 azureTTSSnapshotAliasNotice,
	"tts-1-hd":                   azureLegacyTTSNotice,
	"tts-1-hd-1106":              azureTTSSnapshotAliasNotice,
	"gpt-4o-mini-tts":            "The Azure 2025-03-20 preview retires 2027-01-20; the Azure 2025-12-15 GA version retires 2027-06-15. Check the version of your deployment.",
	"gpt-4o-mini-tts-2025-03-20": "The Azure preview version 2025-03-20 retires 2027-01-20. Azure Speech is a separate API, not a replacement model ID.",
	"gpt-4o-mini-tts-2025-12-15": "The Azure GA version 2025-12-15 retires 2027-06-15. Azure Speech is a separate API, not a replacement model ID.",
	"whisper-1":                  "Azure OpenAI whisper version 001 retires 2027-02-26. For file transcription, consider gpt-transcribe and verify output formats; translation requires a separate migration.",
}

// applyAzureAudioLifecycle replaces inherited retirement notices for the legacy
// audio entries only. Parameters: models is the channel's private catalog map.
// Returns: none; model IDs, prices and format hints are left unchanged.
func applyAzureAudioLifecycle(models map[string]adaptor.ModelConfig) {
	for name, notice := range azureAudioLifecycleNotices {
		if cfg, exists := models[name]; exists {
			cfg.Description = openai.WithoutOpenAILifecycleNotice(cfg.Description) + " [Azure OpenAI lifecycle: " + notice + "]"
			models[name] = cfg
		}
	}
}

// ExcludeFromDefaultModels reports whether modelName should stay selectable but
// not be prefilled in an Azure channel. Parameters: modelName is a catalog ID.
// Returns: true for retiring audio entries; it does not change request routing.
func (a *Adaptor) ExcludeFromDefaultModels(modelName string) bool {
	_, retiring := azureAudioLifecycleNotices[modelName]
	return retiring
}
