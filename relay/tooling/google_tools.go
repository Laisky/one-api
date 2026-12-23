package tooling

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/apitype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// googleToolPlanKey stores the *googleToolPlan of the current upstream attempt on the
// request context.
const googleToolPlanKey = "google_tool_plan"

// EstimateGoogleToolReceipt labels uses that are charged although the answer ended without
// a usage receipt or did not say which tool it used.
const EstimateGoogleToolReceipt = "google_tool_receipt_missing"

// googleToolPlan is what one attempt has to charge for the tools that Google runs.
type googleToolPlan struct {
	channelID int
	// source prices the canonical names as they were quoted at admission.
	source HostedToolPolicy
	tools  *realtime.GeminiToolPlan
}

// servesGoogleTools reports whether an attempt reaches a Gemini model through Google's own
// API, on Vertex AI or the Gemini Developer API. Parameters: meta is the attempt's.
func servesGoogleTools(meta *metalib.Meta) bool {
	if meta == nil {
		return false
	}
	return meta.APIType == apitype.Gemini || meta.APIType == apitype.VertexAI && strings.HasPrefix(strings.ToLower(meta.ActualModelName), "gemini-")
}

// AdmitGoogleTools applies the channel's whitelist and prices to the tools of a request that
// Google runs, records how to charge for them and returns what to reserve: five queries of
// every search, or one grounded prompt of Gemini 2. Parameters: c is the request context,
// request the canonical Chat request, and meta, channel and provider identify the attempt.
// Returns: the declared types of the admitted tools, the quota to reserve, and a
// client-facing refusal that names the tool. Other upstreams have no such tools.
func AdmitGoogleTools(c *gin.Context, request *relaymodel.GeneralOpenAIRequest, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor) ([]string, int64, error) {
	if c == nil {
		return nil, 0, nil // nothing is sent without a request
	}
	c.Set(googleToolPlanKey, (*googleToolPlan)(nil))
	if !servesGoogleTools(meta) {
		return nil, 0, nil
	}
	modelName := resolveModelName(meta, request.Model)
	tools, err := gemini.DeclaredGoogleTools(request, modelName, meta.APIType == apitype.VertexAI)
	if err != nil || len(tools) == 0 {
		return nil, 0, errors.WithStack(err)
	}
	policy := NewGroundingTools(gmw.Ctx(c), hostedToolPolicyFor(meta, channel, provider), modelName)
	plan := &googleToolPlan{channelID: meta.ChannelId, tools: realtime.NewGeminiToolPlan(geminiOpenaiCompatible.GeminiGroundsPerPrompt(modelName))}
	quoted := adaptor.ChannelToolConfig{Pricing: make(map[string]adaptor.ToolPricingConfig, len(tools))}
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		price, err := policy.Admit(tool.Name)
		switch {
		case errors.Is(err, realtime.ErrHostedToolUnpriced):
			return nil, 0, UnsupportedToolError(tool.Spelling)
		case err != nil:
			return nil, 0, errors.Errorf("tool %s is not allowed on this channel (model=%s); update the tooling whitelist or pricing", tool.Spelling, modelName)
		}
		plan.tools.Declare(tool.Name, price)
		quoted.Pricing[tool.Name] = adaptor.ToolPricingConfig{QuotaPerCall: price}
		names = append(names, tool.Name)
	}
	plan.source = HostedToolPolicy{Provider: chatToolProvider{Adaptor: provider, defaults: quoted}}
	c.Set(googleToolPlanKey, plan)
	reserved := policy.Quota(plan.tools.Reserve())
	lg := gmw.GetLogger(c)
	lg.Debug("admitted tools that Google runs", zap.Strings("tools", names), zap.Int64("reserved_quota", reserved))
	return names, reserved, nil
}

// admitChatGoogleTools is AdmitGoogleTools for a request that is sent in the Chat pipeline,
// where the reservation waits in the request context. Parameters: as AdmitGoogleTools.
// Returns: the capabilities of CollectChatBuiltins that need no other admission, or the
// refusal.
func admitChatGoogleTools(c *gin.Context, request *relaymodel.GeneralOpenAIRequest, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor) ([]string, error) {
	names, reserved, err := AdmitGoogleTools(c, request, meta, channel, provider)
	if err != nil || !servesGoogleTools(meta) {
		return nil, err
	}
	if len(names) > 0 {
		c.Set(ctxkey.ResponseFallbackToolAllowanceQuota, helper.SaturatingAdd(c.GetInt64(ctxkey.ResponseFallbackToolAllowanceQuota), reserved))
	}
	// These are all capabilities with a Google equivalent. One that tool_choice switches off
	// is not sent and needs no price.
	return []string{BuiltinWebSearch, BuiltinWebFetch, BuiltinCodeExecution}, nil
}

// googleToolPlanFor returns the plan of an attempt. Parameters: c is the request context and
// meta identifies the attempt. Returns: the plan, or nil without such tools.
func googleToolPlanFor(c *gin.Context, meta *metalib.Meta) *googleToolPlan {
	raw, _ := c.Get(googleToolPlanKey)
	plan, _ := raw.(*googleToolPlan)
	if plan == nil || meta == nil || plan.channelID != meta.ChannelId {
		return nil
	}
	return plan
}

// googleToolCollector derives the receipt of the tools that Google ran from its answer.
type googleToolCollector struct{ answer *realtime.GeminiAnswerTools }

// ObserveResponse reads a buffered answer. Parameters: raw is its JSON.
func (g googleToolCollector) ObserveResponse(raw []byte) { g.answer.Observe(raw) }

// ObserveEvent reads one stream event. Parameters: raw is its data.
func (g googleToolCollector) ObserveEvent(raw []byte) { g.answer.Observe(raw) }

// Receipt returns the uses by canonical name. It takes no parameters. Returns: the receipt
// and whether an answer was seen.
func (g googleToolCollector) Receipt() (HostedToolReceipt, bool) {
	uses, estimated, observed := g.answer.Uses()
	if !observed {
		return HostedToolReceipt{}, false
	}
	receipt := HostedToolReceipt{Calls: uses.Counts(), SearchesReported: true}
	if estimated {
		for name := range receipt.Calls {
			receipt.estimate(name, EstimateGoogleToolReceipt)
		}
	}
	return receipt, true
}

// keepsGoogleTool reports whether a converted request declares a tool in the form of
// Google's native API, or forbids every tool call there, so that the tool is not missed.
// Parameters: body is the converted request and toolType the caller's tool type.
func keepsGoogleTool(body []byte, toolType string) bool {
	name := gemini.GoogleToolName(toolType)
	if name == "" {
		return false
	}
	var native struct {
		Config struct {
			Functions struct {
				Mode string `json:"mode"`
			} `json:"function_calling_config"`
		} `json:"tool_config"`
		Tools []gemini.ChatTools `json:"tools"`
	}
	if json.Unmarshal(body, &native) != nil {
		return false
	}
	for _, tool := range native.Tools {
		if map[string]bool{realtime.HostedWebSearch: tool.GoogleSearch != nil, realtime.HostedEnterpriseSearch: tool.EnterpriseWebSearch != nil,
			realtime.HostedMaps: tool.GoogleMaps != nil, realtime.HostedCodeExecution: tool.CodeExecution != nil, realtime.HostedURLContext: tool.URLContext != nil}[name] {
			return true
		}
	}
	return native.Config.Functions.Mode == "NONE"
}
