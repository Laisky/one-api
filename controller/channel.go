package controller

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/pricing"
)

type channelPayload struct {
	*model.Channel
	Tooling json.RawMessage `json:"tooling"`
}

type channelPayloadMeta struct {
	HiddenModelsProvided   bool
	NullableFieldsProvided map[string]bool
}

const duplicateChannelNameSuffix = " Copy"

func bindChannelPayload(c *gin.Context) (*model.Channel, json.RawMessage, channelPayloadMeta, error) {
	payload := channelPayload{Channel: &model.Channel{}}
	if err := common.UnmarshalBodyReusable(c, &payload); err != nil {
		return nil, nil, channelPayloadMeta{}, errors.Wrap(err, "unmarshal channel payload")
	}

	requestBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, nil, channelPayloadMeta{}, errors.Wrap(err, "get request body")
	}
	rawFields := make(map[string]json.RawMessage)
	if len(requestBody) > 0 {
		if err := json.Unmarshal(requestBody, &rawFields); err != nil {
			return nil, nil, channelPayloadMeta{}, errors.Wrap(err, "unmarshal raw channel fields")
		}
	}
	_, hiddenModelsProvided := rawFields["hidden_models"]
	// Presence is recorded so an explicit null clears a field while an omitted field
	// keeps it; testing_model null selects auto-select instead of being ignored.
	nullableFieldNames := []string{"model_mapping", "model_configs", "system_prompt", "inference_profile_arn_map",
		model.ChannelTestingModelField}
	nullableProvided := make(map[string]bool, len(nullableFieldNames))
	for _, name := range nullableFieldNames {
		if _, ok := rawFields[name]; ok {
			nullableProvided[name] = true
		}
	}
	return payload.Channel, payload.Tooling, channelPayloadMeta{
		HiddenModelsProvided:   hiddenModelsProvided,
		NullableFieldsProvided: nullableProvided,
	}, nil
}

func parseToolingConfigPayload(raw json.RawMessage) (*model.ChannelToolingConfig, bool, error) {
	if raw == nil {
		return nil, false, nil
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, true, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, true, nil
	}

	// Handle the common case where the tooling payload is provided as a JSON string.
	var toolingString string
	if err := json.Unmarshal(trimmed, &toolingString); err == nil {
		if strings.TrimSpace(toolingString) == "" {
			return nil, true, nil
		}
		if strings.EqualFold(strings.TrimSpace(toolingString), "null") {
			return nil, true, nil
		}

		var cfg model.ChannelToolingConfig
		if err := json.Unmarshal([]byte(toolingString), &cfg); err != nil {
			return nil, true, errors.Wrap(err, "unmarshal tooling config string")
		}
		return &cfg, true, nil
	}

	// Otherwise, treat the payload as a JSON object.
	var cfg model.ChannelToolingConfig
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		return nil, true, errors.Wrap(err, "unmarshal tooling config object")
	}
	return &cfg, true, nil
}

// convertAdaptorVideoPricing converts a provider default video tariff into the
// channel model_configs form used by "Load Default". It keeps the realtime
// video-output ratio, which HasData deliberately ignores because it does not
// enable per-second video generation billing. Parameter cfg may be nil. It
// returns nil when the default carries no video pricing at all.
func convertAdaptorVideoPricing(cfg *adaptor.VideoPricingConfig) *model.VideoPricingLocal {
	if cfg == nil || (!cfg.HasData() && cfg.OutputTokenRatio <= 0) {
		return nil
	}
	local := &model.VideoPricingLocal{
		PerSecondUsd:     cfg.PerSecondUsd,
		InputImageUsd:    cfg.InputImageUsd,
		OutputTokenRatio: cfg.OutputTokenRatio,
	}
	if strings.TrimSpace(cfg.BaseResolution) != "" {
		local.BaseResolution = cfg.BaseResolution
	}
	if len(cfg.ResolutionMultipliers) > 0 {
		local.ResolutionMultipliers = make(map[string]float64, len(cfg.ResolutionMultipliers))
		maps.Copy(local.ResolutionMultipliers, cfg.ResolutionMultipliers)
	}
	return local
}

// buildDuplicateChannelName returns the duplicated channel name for the provided source name.
// It trims surrounding whitespace and falls back to "Channel" when the source name is empty.
func buildDuplicateChannelName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = "Channel"
	}
	return trimmed + duplicateChannelNameSuffix
}

// prepareChannelForCreate normalizes a channel before insert.
// It mutates the channel by setting creation timestamps and applying default BaseURL values when needed.
// TestingModel is normalized by the model layer on insert (Channel.NormalizeTestingModel), so
// creation, duplication, and updates share one policy that keeps the SKIP sentinel.
func prepareChannelForCreate(channel *model.Channel) {
	channel.CreatedTime = helper.GetTimestamp()

	// Auto-populate default BaseURL on creation if blank and default exists.
	if (channel.BaseURL == nil || *channel.BaseURL == "") && channel.Type >= 0 {
		if channel.Type < len(channeltype.ChannelBaseURLs) {
			def := channeltype.ChannelBaseURLs[channel.Type]
			if strings.TrimSpace(def) != "" {
				value := strings.TrimRight(def, "/")
				channel.BaseURL = &value
			}
		}
	}
}

// cloneChannelForDuplicate returns a new channel record cloned from the source channel.
// It preserves configuration fields, clears identity and usage fields, and prepares the result for insertion.
func cloneChannelForDuplicate(source *model.Channel) *model.Channel {
	duplicate := *source
	duplicate.Id = 0
	duplicate.UUID = ""
	duplicate.Name = buildDuplicateChannelName(source.Name)
	duplicate.CreatedAt = 0
	duplicate.UpdatedAt = 0
	duplicate.CreatedTime = 0
	duplicate.TestTime = 0
	duplicate.ResponseTime = 0
	duplicate.Balance = 0
	duplicate.BalanceUpdatedTime = 0
	duplicate.UsedQuota = 0
	duplicate.HiddenModelsProvided = false
	duplicate.NullableFieldsProvided = nil
	prepareChannelForCreate(&duplicate)
	return &duplicate
}

// buildChannelResponsePayload renders a channel response with strict external identifiers and optional tooling JSON.
// Parameters:
//   - lg: request-scoped logger used for non-fatal tooling serialization diagnostics.
//   - c: current request context used for channel configuration logging.
//   - channel: channel row to serialize.
//
// Return values:
//   - any: JSON-ready channel response payload.
func buildChannelResponsePayload(c *gin.Context, lg glog.Logger, channel *model.Channel) any {
	response := gin.H{}
	// Build from the explicit boundary DTO (byte-identical to the retired
	// Channel.MarshalJSON) so the internal integer id never crosses the API, then
	// splice the optional tooling JSON as before.
	if payload, err := json.Marshal(channel.ToResponse()); err == nil {
		if err = json.Unmarshal(payload, &response); err != nil && lg != nil {
			lg.Error("failed to unmarshal channel response payload", append(channel.Ref().Zap(), zap.Error(err))...)
		}
	} else if lg != nil {
		lg.Error("failed to marshal channel response payload", append(channel.Ref().Zap(), zap.Error(err))...)
	}

	if tooling := channel.GetToolingConfigWithContext(gmw.Ctx(c)); tooling != nil {
		if data, err := json.Marshal(tooling); err == nil {
			toolingStr := string(data)
			response["tooling"] = toolingStr
		} else if lg != nil {
			lg.Error("failed to marshal tooling config", append(channel.Ref().Zap(), zap.Error(err))...)
		}
	}

	return response
}

// GetAllChannels lists channel records with pagination and optional sorting parameters.
func GetAllChannels(c *gin.Context) {
	p, _ := strconv.Atoi(c.Query("p"))
	if p < 0 {
		p = 0
	}

	// Get page size from query parameter, default to config value
	size, _ := strconv.Atoi(c.Query("size"))
	if size <= 0 {
		size = config.DefaultItemsPerPage
	}
	if size > config.MaxItemsPerPage {
		size = config.MaxItemsPerPage
	}

	sortBy := c.Query("sort")
	sortOrder := c.Query("order")
	if sortOrder == "" {
		sortOrder = "desc"
	}

	channels, err := model.GetAllChannels(p*size, size, "limited", sortBy, sortOrder)
	if err != nil {
		helper.RespondError(c, err)
		return
	}

	// Get total count for pagination
	totalCount, err := model.GetChannelCount()
	if err != nil {
		helper.RespondError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    buildChannelListResponse(channels),
		"total":   totalCount,
	})
}

// SearchChannels performs a keyword search across channels and returns the matching results.
func SearchChannels(c *gin.Context) {
	keyword := c.Query("keyword")
	sortBy := c.Query("sort")
	sortOrder := c.Query("order")
	if sortOrder == "" {
		sortOrder = "desc"
	}

	channels, err := model.SearchChannels(keyword, sortBy, sortOrder)
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    buildChannelListResponse(channels),
	})
}

// GetChannel retrieves a single channel by ID and returns its configuration with secret fields masked.
func GetChannel(c *gin.Context) {
	lg := gmw.GetLogger(c)
	id, err := resolveChannelRef(c.Param("id"))
	if err != nil {
		respondResourceRefError(c, err)
		return
	}
	channel, err := model.GetChannelById(id, false)
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    buildChannelResponsePayload(c, lg, channel),
	})
}

// DuplicateChannel clones the specified channel server-side and persists the duplicate.
// It reads the original with secret fields available on the server, clears usage fields, and returns the new channel identifier and name.
func DuplicateChannel(c *gin.Context) {
	id, err := resolveChannelRef(c.Param("id"))
	if err != nil {
		respondResourceRefError(c, err)
		return
	}

	source, err := model.GetChannelById(id, true)
	if err != nil {
		helper.RespondError(c, err)
		return
	}

	duplicate := cloneChannelForDuplicate(source)
	if err := duplicate.Insert(); err != nil {
		helper.RespondError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"uuid": duplicate.UUID,
			"name": duplicate.Name,
		},
	})
}

// AddChannel creates one or more channels using the posted configuration payload.
func AddChannel(c *gin.Context) {
	channel, toolingRaw, payloadMeta, err := bindChannelPayload(c)
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	channel.UUID = ""
	channel.HiddenModelsProvided = payloadMeta.HiddenModelsProvided
	channel.NullableFieldsProvided = payloadMeta.NullableFieldsProvided

	// Disallow empty channel name
	if strings.TrimSpace(channel.Name) == "" {
		helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Channel name is required")))
		return
	}
	if channel.Group, err = resolveChannelGroups(channel.Group, ""); err != nil {
		helper.RespondError(c, err)
		return
	}

	// Validate inference profile ARN map if provided
	if channel.InferenceProfileArnMap != nil && *channel.InferenceProfileArnMap != "" {
		err = model.ValidateInferenceProfileArnMapJSON(*channel.InferenceProfileArnMap)
		if err != nil {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Invalid inference profile ARN map: "+err.Error())))
			return
		}
	}

	if toolingCfg, provided, err := parseToolingConfigPayload(toolingRaw); err != nil {
		helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Invalid tooling config: "+err.Error())))
		return
	} else if provided {
		if err := channel.SetToolingConfig(toolingCfg); err != nil {
			helper.RespondError(c, errors.New("Failed to persist tooling config: "+err.Error()))
			return
		}
	}

	prepareChannelForCreate(channel)
	keys := strings.Split(channel.Key, "\n")
	channels := make([]model.Channel, 0, len(keys))
	for _, key := range keys {
		if key == "" {
			continue
		}
		localChannel := *channel
		localChannel.Key = key
		channels = append(channels, localChannel)
	}
	// API Key is optional: when no non-empty key line is provided, still create a
	// single channel with an empty key instead of inserting an empty batch.
	if len(channels) == 0 {
		localChannel := *channel
		localChannel.Key = ""
		channels = append(channels, localChannel)
	}
	err = model.BatchInsertChannels(channels)
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
}

// DeleteChannel removes the channel identified by the path parameter.
func DeleteChannel(c *gin.Context) {
	id, err := resolveChannelRef(c.Param("id"))
	if err != nil {
		respondResourceRefError(c, err)
		return
	}
	channel := model.Channel{Id: id}
	err = channel.Delete()
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
}

// DeleteDisabledChannel removes all channels currently marked as disabled and returns the affected row count.
func DeleteDisabledChannel(c *gin.Context) {
	rows, err := model.DeleteDisabledChannel()
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    rows,
	})
}

// UpdateChannel updates the channel configuration or status based on the posted payload.
func UpdateChannel(c *gin.Context) {
	lg := gmw.GetLogger(c)
	statusOnly := c.Query("status_only")
	channel, toolingRaw, payloadMeta, err := bindChannelPayload(c)
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	ref, err := preferUUIDRef(channel.UUID, channel.Id)
	if err != nil {
		respondResourceRefError(c, err)
		return
	}
	channel.Id, err = resolveChannelRef(ref)
	if err != nil {
		respondResourceRefError(c, err)
		return
	}
	channel.UUID = ""
	channel.HiddenModelsProvided = payloadMeta.HiddenModelsProvided
	channel.NullableFieldsProvided = payloadMeta.NullableFieldsProvided

	// Validate inference profile ARN map if provided
	if channel.InferenceProfileArnMap != nil && *channel.InferenceProfileArnMap != "" {
		err = model.ValidateInferenceProfileArnMapJSON(*channel.InferenceProfileArnMap)
		if err != nil {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Invalid inference profile ARN map: "+err.Error())))
			return
		}
	}

	if statusOnly != "" {
		// Only update status safely. channel.Id is always positive here:
		// resolveChannelRef returns an error rather than a non-positive id.
		if channel.Status != model.ChannelStatusEnabled && channel.Status != model.ChannelStatusManuallyDisabled && channel.Status != model.ChannelStatusAutoDisabled {
			helper.RespondErrorWithStatus(c, http.StatusBadRequest, errkind.InvalidRequestErr(errors.New("Invalid channel status")))
			return
		}
		if err := model.SetChannelStatusWithContext(gmw.Ctx(c), channel.Id, channel.Status); err != nil {
			lg.Error("channel status update failed", zap.String("channel_uuid", ref), zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to update channel status."})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
		return
	}

	// Disallow empty name on full update
	if strings.TrimSpace(channel.Name) == "" {
		helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Channel name cannot be empty")))
		return
	}
	if err := normalizeChannelUpdateGroups(channel); err != nil {
		helper.RespondError(c, err)
		return
	}

	if toolingCfg, provided, err := parseToolingConfigPayload(toolingRaw); err != nil {
		helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Invalid tooling config: "+err.Error())))
		return
	} else if provided {
		if err := channel.SetToolingConfig(toolingCfg); err != nil {
			helper.RespondError(c, errors.New("Failed to persist tooling config: "+err.Error()))
			return
		}
	}

	err = channel.UpdateWithContext(gmw.Ctx(c))
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    buildChannelResponsePayload(c, lg, channel),
	})
}

// GetChannelPricing returns the pricing configuration associated with the specified channel.
func GetChannelPricing(c *gin.Context) {
	lg := gmw.GetLogger(c)
	id, err := resolveChannelRef(c.Param("id"))
	if err != nil {
		respondResourceRefError(c, err)
		return
	}
	channel, err := model.GetChannelById(id, false)
	if err != nil {
		helper.RespondError(c, err)
		return
	}

	// Get from unified ModelConfigs only (after migration)
	ctx := gmw.Ctx(c)
	modelRatio := channel.GetModelRatioFromConfigsWithContext(ctx)
	completionRatio := channel.GetCompletionRatioFromConfigsWithContext(ctx)

	// Also get the unified ModelConfigs
	modelConfigs := channel.GetModelPriceConfigsWithContext(ctx)
	tooling := channel.GetToolingConfigWithContext(ctx)

	// Debug logging to help identify data issues
	if len(modelConfigs) > 0 {
		var modelNames []string
		for modelName := range modelConfigs {
			modelNames = append(modelNames, modelName)
		}
		if lg != nil {
			lg.Info("Channel returning model configs",
				append(channel.Ref().Zap(),
					zap.Int("channel_type", channel.Type),
					zap.Any("models", modelNames))...)
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"model_ratio":      modelRatio,
			"completion_ratio": completionRatio,
			"model_configs":    modelConfigs,
			"tooling":          tooling,
		},
	})
}

// UpdateChannelPricing replaces the channel pricing configuration using either legacy ratios or the unified model config format.
func UpdateChannelPricing(c *gin.Context) {
	id, err := resolveChannelRef(c.Param("id"))
	if err != nil {
		respondResourceRefError(c, err)
		return
	}

	var request struct {
		ModelRatio      map[string]float64                `json:"model_ratio"`
		CompletionRatio map[string]float64                `json:"completion_ratio"`
		ModelConfigs    map[string]model.ModelConfigLocal `json:"model_configs"`
		Tooling         json.RawMessage                   `json:"tooling"`
	}

	err = c.ShouldBindJSON(&request)
	if err != nil {
		// Malformed request body: the caller sent JSON this endpoint cannot bind.
		helper.RespondError(c, errkind.InvalidRequestErr(err))
		return
	}

	channel, err := model.GetChannelById(id, false)
	if err != nil {
		helper.RespondError(c, err)
		return
	}
	// This endpoint never changes the testing model. Leaving the value just loaded
	// would make the save re-assert it and overwrite a selection (such as SKIP)
	// saved concurrently, so omit it and let the update keep the stored value.
	channel.TestingModel = nil

	// Handle both old format (separate model_ratio and completion_ratio) and new format (unified model_configs)
	if len(request.ModelConfigs) > 0 {
		// New unified format - preferred approach
		err = channel.SetModelPriceConfigs(request.ModelConfigs)
		if err != nil {
			helper.RespondError(c, errors.New("Failed to set model configs: "+err.Error()))
			return
		}
	} else if len(request.ModelRatio) > 0 || len(request.CompletionRatio) > 0 {
		// Old format - convert to unified format automatically
		modelConfigs := make(map[string]model.ModelConfigLocal)

		// Collect all model names from both ratios
		allModelNames := make(map[string]bool)
		for modelName := range request.ModelRatio {
			allModelNames[modelName] = true
		}
		for modelName := range request.CompletionRatio {
			allModelNames[modelName] = true
		}

		// Create ModelPriceLocal entries for each model
		for modelName := range allModelNames {
			config := model.ModelConfigLocal{}

			if request.ModelRatio != nil {
				if ratio, exists := request.ModelRatio[modelName]; exists {
					config.Ratio = ratio
				}
			}

			if request.CompletionRatio != nil {
				if completionRatio, exists := request.CompletionRatio[modelName]; exists {
					config.CompletionRatio = completionRatio
				}
			}

			// Only add if we have some pricing data
			if config.Ratio != 0 || config.CompletionRatio != 0 {
				modelConfigs[modelName] = config
			}
		}

		// Save to unified ModelConfigs only
		err = channel.SetModelPriceConfigs(modelConfigs)
		if err != nil {
			helper.RespondError(c, errors.New("Failed to set model configs: "+err.Error()))
			return
		}
	}

	toolingCfg, provided, err := parseToolingConfigPayload(request.Tooling)
	if err != nil {
		helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Invalid tooling config: "+err.Error())))
		return
	}

	// Validate the request independently of the previously loaded row. The
	// transaction applies it again to the current locked configuration.
	if provided {
		if err := (&model.Channel{}).SetToolingConfig(toolingCfg); err != nil {
			helper.RespondError(c, errors.New("Failed to set tooling config: "+err.Error()))
			return
		}
	}

	err = channel.UpdatePricingWithContext(gmw.Ctx(c), len(request.ModelConfigs) > 0 || len(request.ModelRatio) > 0 || len(request.CompletionRatio) > 0, toolingCfg, provided)
	if err != nil {
		helper.RespondError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
}

// GetChannelDefaultPricing returns adapter-provided default pricing metadata for the supplied channel type.
func GetChannelDefaultPricing(c *gin.Context) {
	channelType, err := strconv.Atoi(c.Query("type"))
	if err != nil {
		helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Invalid channel type: "+err.Error())))
		return
	}

	var (
		defaultPricing  map[string]adaptor.ModelConfig
		providerAdaptor adaptor.Adaptor
	)

	// OpenAI-compatible channels use global pricing so operators can mix models from
	// multiple providers without defining per-channel price maps.
	if channeltype.IsOpenAICompatible(channelType) {
		// Use global pricing manager to get pricing from all adapters
		defaultPricing = pricing.GetGlobalModelPricing()
	} else {
		// For specific channel types, use their adapter's default pricing
		// Convert channel type to API type first
		apiType := channeltype.ToAPIType(channelType)
		providerAdaptor = relay.GetAdaptor(apiType)
		if providerAdaptor == nil {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Unsupported channel type")))
			return
		}
		// OpenAI-compatible channel types share the OpenAI adaptor, so it has to be
		// bound to this channel type or the admin UI offers OpenAI's price list as
		// the defaults for a Doubao/MiniMax/BaiduV2/... channel.
		if aware, ok := providerAdaptor.(adaptor.ChannelTypeAware); ok {
			aware.SetChannelType(channelType)
		}
		defaultPricing = providerAdaptor.GetDefaultModelPricing()
	}

	// Separate model ratios and completion ratios for UI compatibility
	modelRatios := make(map[string]float64)
	completionRatios := make(map[string]float64)

	for model, price := range defaultPricing {
		modelRatios[model] = price.Ratio
		// Include all completion ratios, including 0 (which is valid pricing info)
		completionRatios[model] = price.CompletionRatio
	}

	modelConfigs, err := exportDefaultModelPricing(defaultPricing)
	if err != nil {
		helper.RespondError(c, errors.Wrap(err, "export default channel pricing"))
		return
	}

	var toolingConfigJSON string
	if toolingProvider, ok := providerAdaptor.(adaptor.ToolingDefaultsProvider); ok {
		tooling := convertAdaptorTooling(toolingProvider.DefaultToolingConfig())
		if tooling != nil {
			data, err := json.Marshal(tooling)
			if err != nil {
				helper.RespondError(c, errors.New("Failed to serialize tooling config: "+err.Error()))
				return
			}
			toolingConfigJSON = string(data)
		}
	}

	// Convert to JSON
	modelRatioJSON, err := json.Marshal(modelRatios)
	if err != nil {
		helper.RespondError(c, errors.New("Failed to serialize model ratios: "+err.Error()))
		return
	}

	completionRatioJSON, err := json.Marshal(completionRatios)
	if err != nil {
		helper.RespondError(c, errors.New("Failed to serialize completion ratios: "+err.Error()))
		return
	}

	modelConfigsJSON, err := json.Marshal(modelConfigs)
	if err != nil {
		helper.RespondError(c, errors.New("Failed to serialize model configs: "+err.Error()))
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"model_ratio":      string(modelRatioJSON),
			"completion_ratio": string(completionRatioJSON),
			"model_configs":    string(modelConfigsJSON),
			"tooling":          toolingConfigJSON,
		},
	})
}

// convertAdaptorTooling translates provider default tooling metadata into the
// channel-scoped DTO representation used by persistence and API responses.
func convertAdaptorTooling(cfg adaptor.ChannelToolConfig) *model.ChannelToolingConfig {
	if len(cfg.Whitelist) == 0 && len(cfg.Pricing) == 0 {
		return nil
	}
	tooling := &model.ChannelToolingConfig{}
	if len(cfg.Whitelist) > 0 {
		tooling.Whitelist = append([]string(nil), cfg.Whitelist...)
	}
	if len(cfg.Pricing) > 0 {
		tooling.Pricing = make(map[string]model.ToolPricingLocal, len(cfg.Pricing))
		for tool, price := range cfg.Pricing {
			tooling.Pricing[tool] = model.ToolPricingLocal{
				UsdPerCall:   price.UsdPerCall,
				QuotaPerCall: price.QuotaPerCall,
			}
		}
	}
	if len(tooling.Whitelist) == 0 && len(tooling.Pricing) == 0 {
		return nil
	}
	return tooling
}
