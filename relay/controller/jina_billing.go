package controller

import (
	"context"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/model"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/jina"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

// prepareJinaBudget validates a mapped request and stores a conservative allowance.
// It returns prompt usage for admission, or a client error before any paid dispatch.
func prepareJinaBudget(c *gin.Context, m *metalib.Meta, request *relaymodel.GeneralOpenAIRequest) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	budget, err := jina.QuoteRequest(request, m.Mode)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "unbounded_jina_request", http.StatusBadRequest)
	}
	jina.StoreBillingBudget(c, budget)
	if m.Mode == relaymode.Embeddings {
		storeEmbeddingInputMedia(c, &relaymodel.EmbeddingMediaItems{Images: budget.Images})
	}
	return &relaymodel.Usage{PromptTokens: budget.Input, TotalTokens: budget.Input}, nil
}

// preConsumeJinaQuota resolves effective flat prices and physically reserves the
// complete allowance, even for trusted/unlimited tokens. An embedding block
// prices the whole allowance at the highest token price settlement could apply
// to the request's modalities. It returns a reservation or an error; no paid
// work is dispatched when admission or pricing is uncertain.
func preConsumeJinaQuota(c *gin.Context, m *metalib.Meta) (int64, *relaymodel.ErrorWithStatusCode) {
	budget, ok := jina.GetBillingBudget(c)
	if !ok {
		return 0, openai.ErrorWrapper(errors.New("jina billing allowance missing"), "jina_billing_not_prepared", http.StatusInternalServerError)
	}
	configs := getChannelModelConfigs(c)
	inputOverrides, outputOverrides := getChannelRatios(c)
	provider := &jina.Adaptor{}
	cfg, found := pricing.ResolveModelConfig(m.ActualModelName, configs, provider, m.StartTime)
	if !found || len(cfg.Tiers) > 0 || cfg.PerCall != nil {
		return 0, openai.ErrorWrapper(errors.New("jina conservative admission requires verified flat token pricing"), "unsupported_jina_pricing", http.StatusBadRequest)
	}
	inputRatio := pricing.ResolveModelRatioAt(m.ActualModelName, configs, inputOverrides, provider, m.StartTime)
	outputRatio := pricing.ResolveCompletionRatioAt(m.ActualModelName, configs, outputOverrides, provider, m.StartTime)
	reserveRatio, apiErr := jinaEmbeddingReserveRatio(m, configs, budget, inputRatio)
	if apiErr != nil {
		return 0, apiErr
	}
	amount, err := jina.BudgetQuota(budget, reserveRatio, outputRatio, c.GetFloat64(ctxkey.ChannelRatio))
	if err != nil {
		return 0, openai.ErrorWrapper(err, "invalid_jina_pricing", http.StatusBadRequest)
	}
	if amount > 0 {
		if err := model.PreConsumeTokenQuota(gmw.Ctx(c), m.TokenId, amount); err != nil {
			return 0, openai.ErrorWrapper(err, "pre_consume_token_quota_failed", http.StatusForbidden)
		}
		syncUserQuotaCacheAfterPreConsume(gmw.Ctx(c), m.UserId, amount, "jina_preconsume")
	}
	return amount, nil
}

// JinaAttemptMayHaveCost reports whether automatic replay would risk another paid
// inference. HTTP rejection before inference is distinguished from an ambiguous
// timeout, broken stream, missing usage, or server error after dispatch.
func JinaAttemptMayHaveCost(c *gin.Context) bool {
	return c != nil && c.GetInt(ctxkey.Channel) == channeltype.Jina &&
		c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) && !jina.RejectedBeforeInference(c)
}

// settleJinaRetainedReservation turns an unreconciled, possibly forwarded Jina
// attempt into an explicitly estimated consume record. It never debits the hold
// twice. All asynchronous data is snapshotted before c can be recycled.
func settleJinaRetainedReservation(c *gin.Context) bool {
	if !JinaAttemptMayHaveCost(c) || c.GetBool(ctxkey.BillingReconciled) {
		return false
	}
	amount := c.GetInt64(ctxkey.PreConsumedQuotaAmount)
	if amount <= 0 {
		return false
	}
	markBillingReconciled(c)
	m := metalib.GetByContext(c)
	entry := &model.Log{UserId: m.UserId, ChannelId: m.ChannelId, ModelName: m.ActualModelName,
		TokenName: m.TokenName, RequestId: c.GetString(ctxkey.RequestId), IsStream: m.IsStream,
		Content:  "Conservative Jina reservation retained: upstream completion or usage could not be verified",
		Metadata: billingEstimateMetadata(nil, "jina_unresolved_upstream_attempt")}
	model.SetLogExternalUUIDs(entry, m.UserUUID, m.ChannelUUID, m.TokenUUID)
	tokenID, provID, userID, requestID := m.TokenId, c.GetInt(ctxkey.ProvisionalLogId), m.UserId, entry.RequestId
	goDetachedBillingWork(relayctx.Detach(c), "settleJinaRetainedReservation", func(ctx context.Context) {
		billing.PostConsumeQuotaWithLog(ctx, tokenID, 0, amount, entry, provID)
		if requestID != "" {
			if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, amount); err != nil {
				gmw.GetLogger(ctx).Error("record retained jina reservation failed", zap.Error(err))
			}
		}
	})
	return true
}

// exactJinaUsageQuota prices Jina receipt evidence using checked decimal
// arithmetic, never the shared float fallback. Oversized receipts remain labelled
// estimates. Unrepresentable fees retain a bounded charge and require review.
// embedding is the resolved embedding block of an embeddings request (nil
// otherwise); it prices the receipt by the shared modality rule.
func exactJinaUsageQuota(ctx context.Context, m *metalib.Meta, usage *relaymodel.Usage,
	calculated, reserved int64, inputRatio, completionRatio, groupRatio float64,
	embedding *relayadaptor.EmbeddingPricingConfig) int64 {
	if m.ChannelType != channeltype.Jina {
		return calculated
	}
	if usage.PromptTokens > jina.MaxBillingTokens || usage.CompletionTokens > jina.MaxBillingTokens ||
		(usage.PromptTokens >= 0 && usage.CompletionTokens > jina.MaxBillingTokens-usage.PromptTokens) {
		usage.BillingEstimateReason = "jina_oversized_receipt_evidence"
	}
	amount, err := jinaReceiptQuota(usage, inputRatio, completionRatio, groupRatio, embedding)
	if err != nil {
		usage.BillingEstimateReason = "jina_unrepresentable_receipt_requires_reconciliation"
		gmw.GetLogger(ctx).Error("jina usage cannot be settled exactly; manual reconciliation required", zap.Error(err))
		return max(amount, reserved)
	}
	return amount
}

// resolveJinaEmbeddingBlock returns the embedding block that token settlement
// resolves for a Jina embeddings request (the same layers Compute uses), or nil
// for other channels, other modes, or a model without a block.
func resolveJinaEmbeddingBlock(m *metalib.Meta, modelName string, configs map[string]model.ModelConfigLocal) *relayadaptor.EmbeddingPricingConfig {
	if m == nil || m.ChannelType != channeltype.Jina || m.Mode != relaymode.Embeddings {
		return nil
	}
	cfg, ok := pricing.ResolveModelConfigRatioOnly(modelName, configs, &jina.Adaptor{}, m.StartTime)
	if !ok || cfg.Embedding == nil || !cfg.Embedding.HasData() {
		return nil
	}
	return cfg.Embedding
}

// jinaEmbeddingReserveRatio returns the token ratio that covers every price
// settlement could apply to a Jina embeddings allowance: the plain input ratio,
// the block's text and document prices, and its image price when the request
// carries images. Jina bills every modality in tokens, so a block that prices
// images per unit cannot be matched to a receipt and is refused before
// dispatch. Requests without a block keep inputRatio unchanged. It returns the
// ratio or a client error.
func jinaEmbeddingReserveRatio(m *metalib.Meta, configs map[string]model.ModelConfigLocal, budget jina.BillingBudget, inputRatio float64) (float64, *relaymodel.ErrorWithStatusCode) {
	block := resolveJinaEmbeddingBlock(m, m.ActualModelName, configs)
	if block == nil {
		return inputRatio, nil
	}
	var present relaymodel.EmbeddingInputModalities
	if budget.Images > 0 {
		if block.UsdPerImage > 0 {
			return 0, openai.ErrorWrapper(errors.New("jina bills image embeddings in tokens; configure image_token_ratio instead of usd_per_image"),
				"unsupported_jina_pricing", http.StatusBadRequest)
		}
		present = relaymodel.EmbeddingInputImage
	}
	ratios := quotautil.ResolveEmbeddingTokenRatios(block, inputRatio)
	return max(inputRatio, ratios.Highest(present), ratios.Document), nil
}

// jinaReceiptQuota prices a Jina receipt in checked decimal arithmetic. With an
// embedding block it evaluates quotautil.PlanEmbeddingPrompt, the rule shared
// with Compute, and labels an upper-bound charge for tokens the receipt did not
// attribute; otherwise it applies the flat ReceiptQuota. Parameters: usage is
// the receipt, the ratios are the resolved prices and embedding the block (nil
// allowed). It returns the quota and any arithmetic error.
func jinaReceiptQuota(usage *relaymodel.Usage, inputRatio, completionRatio, groupRatio float64, embedding *relayadaptor.EmbeddingPricingConfig) (int64, error) {
	usage.BillingUpperBoundReason = ""
	plan, ok := quotautil.PlanEmbeddingPrompt(usage.PromptTokens, usage.PromptTokensDetails, embedding, inputRatio, usage.EmbeddingMedia.Modalities())
	if !ok {
		amount, err := jina.ReceiptQuota(usage.PromptTokens, usage.CompletionTokens, inputRatio, completionRatio, groupRatio)
		if err != nil {
			return amount, errors.Wrap(err, "price jina receipt")
		}
		return amount, nil
	}
	parts := make([]jina.ReceiptPart, 0, len(plan.Tokens)+len(plan.Units)+1)
	for _, line := range plan.Tokens {
		parts = append(parts, jina.ReceiptPart{Quantity: float64(line.Tokens), Factors: []float64{line.Ratio}})
	}
	for _, unit := range plan.Units {
		parts = append(parts, jina.ReceiptPart{Quantity: unit.Units, Factors: []float64{unit.UsdPerUnit, billingratio.QuotaPerUsd}})
	}
	parts = append(parts, jina.ReceiptPart{Quantity: float64(max(usage.CompletionTokens, 0)), Factors: []float64{inputRatio, completionRatio}})
	if plan.UpperBound && groupRatio != 0 {
		usage.BillingUpperBoundReason = quotautil.EmbeddingUpperBoundReason
	}
	amount, err := jina.WeightedReceiptQuota(parts, groupRatio)
	if err != nil {
		return amount, errors.Wrap(err, "price jina embedding receipt by modality")
	}
	return amount, nil
}
