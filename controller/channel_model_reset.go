package controller

import (
	"net/http"
	"slices"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/channeltype"
)

// channelModelResetOutcome reports a reset using public UUIDs and safe metadata,
// without serializing credentials, internal IDs, or pricing/configuration values.
type channelModelResetOutcome struct {
	UUID       string                           `json:"uuid"`
	Name       string                           `json:"name"`
	Success    bool                             `json:"success"`
	ModelCount int                              `json:"model_count,omitempty"`
	Message    string                           `json:"message,omitempty"`
	Conflict   *model.ChannelModelResetConflict `json:"conflict,omitempty"`
}

// channelModelResetSummary distinguishes successful resets, policy rejections,
// and operational failures for an entire server-side channel snapshot.
type channelModelResetSummary struct {
	Total    int                        `json:"total"`
	Reset    int                        `json:"reset"`
	Rejected int                        `json:"rejected"`
	Failed   int                        `json:"failed"`
	Results  []channelModelResetOutcome `json:"results"`
}

// defaultChannelResetCatalog returns the provider-specific reset knowledge for
// the locked channel, never the union of every provider's models: the
// zero-config defaults the channel editor recommends, the complete provider
// catalog, and a servability check that keeps non-default catalog models the
// channel's own mapping and pricing make servable (including Azure Speech
// aliases that carry their own character tariff). A Speech-only Azure channel,
// such as a standalone Speech resource whose every model routes to Azure
// Speech, gets an empty catalog: Speech has no zero-config defaults, so the
// reset refuses with no_default_models and never replaces its models, aliases
// or prices with Azure OpenAI chat defaults. Parameters: channel is the locked
// channel row. Returns: the catalog for model.ResetChannelModelsToDefaults.
func defaultChannelResetCatalog(channel *model.Channel) model.ChannelResetCatalog {
	if channel == nil {
		return model.ChannelResetCatalog{}
	}
	known := channelId2Models[channel.Type]
	if channel.Type == channeltype.Azure {
		cfg, _ := channel.LoadConfig()
		if azure.SpeechOnly(channel.Type, cfg.AzureSpeechEndpoint, channel.GetSupportedModelNames(), channel.GetModelMapping()) {
			return model.ChannelResetCatalog{}
		}
		if azure.SpeechEnabled(channel.Type, cfg.AzureSpeechEndpoint) {
			// The Speech targets, and the aliases this channel explicitly maps to
			// them, are valid mapping and pricing keys on a channel that opted
			// in, so its Speech aliases remain retention candidates. The
			// servability check still requires each target's tariff, and none
			// is written as a default: Speech needs an operator tariff.
			known = append(slices.Clone(known), azure.SpeechOpenAIVoices, azure.SpeechOpenAIHDVoices)
			mapping := channel.GetModelMapping()
			var aliases []string
			for alias := range mapping {
				if azure.IsSpeechModel(azure.MappedModelName(alias, mapping)) && !slices.Contains(known, alias) {
					aliases = append(aliases, alias)
				}
			}
			// Map iteration order is random; keep the catalog order stable.
			slices.Sort(aliases)
			known = append(known, aliases...)
		}
	}
	return model.ChannelResetCatalog{
		Defaults: channelId2DefaultModels[channel.Type],
		Known:    known,
		Servable: explicitlyServableModels,
	}
}

// ResetChannelModels handles an administrator's single-channel reset request.
// The server resolves the UUID and validates the locked, current configuration;
// a policy rejection returns HTTP 409 without changing the channel or abilities.
func ResetChannelModels(c *gin.Context) {
	lg := gmw.GetLogger(c)
	id, err := resolveChannelRef(c.Param("id"))
	if err != nil {
		respondResourceRefError(c, err)
		return
	}
	channel, err := model.ResetChannelModelsToDefaults(gmw.Ctx(c), id, defaultChannelResetCatalog)
	if err != nil {
		var conflict *model.ChannelModelResetConflict
		if errors.As(err, &conflict) {
			c.JSON(http.StatusConflict, gin.H{"success": false, "message": conflict.Error(), "conflict": conflict})
			return
		}
		if lg != nil {
			lg.Error("channel model reset failed", zap.String("channel_uuid", c.Param("id")), zap.Error(err))
		}
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to reset channel models. No changes were applied."})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": channelModelResetOutcome{
			UUID: channel.UUID, Name: channel.Name, Success: true,
			ModelCount: len(channel.GetSupportedModelNames()),
		},
	})
}

// ResetSelectedChannelModels applies the safety contract to confirmed channel UUIDs only.
// Each channel is atomic; conflicts leave it untouched without blocking eligible selected channels.
func ResetSelectedChannelModels(c *gin.Context) {
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)
	targets, err := selectedChannelTargets(c, true)
	if err != nil {
		respondListSelectionError(c, err)
		return
	}
	summary := channelModelResetSummary{Total: len(targets), Results: make([]channelModelResetOutcome, 0, len(targets))}
	for _, target := range targets {
		outcome := channelModelResetOutcome{UUID: target.UUID, Name: target.Name}
		if ctx.Err() != nil {
			summary.Failed++
			outcome.Message = "The request was canceled before this channel was reset."
			summary.Results = append(summary.Results, outcome)
			continue
		}
		channel, err := model.ResetChannelModelsToDefaults(ctx, target.Id, defaultChannelResetCatalog)
		if err != nil {
			var conflict *model.ChannelModelResetConflict
			if errors.As(err, &conflict) {
				summary.Rejected++
				outcome.Conflict = conflict
				outcome.Message = conflict.Error()
			} else {
				summary.Failed++
				outcome.Message = "Failed to reset this channel. No changes were applied to it."
				if lg != nil {
					lg.Error("bulk channel model reset failed", zap.String("channel_uuid", target.UUID), zap.Error(err))
				}
			}
		} else {
			summary.Reset++
			outcome.Success = true
			outcome.ModelCount = len(channel.GetSupportedModelNames())
		}
		summary.Results = append(summary.Results, outcome)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": summary})
}
