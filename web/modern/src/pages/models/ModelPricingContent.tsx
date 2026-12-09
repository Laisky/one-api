import { Badge } from '@/components/ui/badge';
import { Separator } from '@/components/ui/separator';
import { formatTierThreshold } from './tier-threshold';
import { AudioTariffDetails } from './AudioTariffDetails';
import { CurrentTariffNotice } from './CurrentTariffNotice';
import { applyDisplayTariff, selectEffectiveTariff } from './effective-tariff';
import type { ModelDisplayData } from './ModelPricingModal';
import { ModelPricingWindows } from './ModelPricingWindows';
import { PerPagePricingSection } from './PerPagePricing';
import { formatUsd, formatUsdRaw, type TrFn } from './pricing-format';
import { PriceCell, PriceGrid, PricingSection } from './PricingPrimitives';
import { useTimeWindowSnapshot } from './use-time-window-snapshot';
import { TierEmbeddingPrices } from './TierEmbeddingPrices';

/**
 * PricingContent renders the pricing sections and model metadata of one model.
 * Parameters: data is the server display payload; tr and locale localize labels.
 * Returns: the pricing body. Price sections render the tariff in effect now,
 * selected from the server-computed tariffs by the live window snapshot.
 */
export function PricingContent({
  modelName: _modelName,
  data: source,
  channelName: _channelName,
  tr,
  locale,
}: {
  modelName: string;
  data: ModelDisplayData;
  channelName: string;
  tr: TrFn;
  locale: string;
}) {
  // One live snapshot drives both the current tariff and the window cards.
  const windowSnapshot = useTimeWindowSnapshot(source.time_windows);
  const tariffSelection = selectEffectiveTariff(source, windowSnapshot.activeIndex);
  const data = applyDisplayTariff(source, tariffSelection.tariff);
  const hasCache =
    (data.cached_input_price !== undefined && data.cached_input_price !== data.input_price) ||
    (data.cache_write_5m_price !== undefined && data.cache_write_5m_price > 0) ||
    (data.cache_write_1h_price !== undefined && data.cache_write_1h_price > 0);
  const hasTierCacheWrite5m = data.tiers?.some((tier) => (tier.cache_write_5m_price ?? 0) > 0);
  const hasTierCacheWrite1h = data.tiers?.some((tier) => (tier.cache_write_1h_price ?? 0) > 0);
  const hasMetadata =
    (data.description && data.description.trim().length > 0) ||
    (data.context_length !== undefined && data.context_length > 0) ||
    (data.max_output_tokens !== undefined && data.max_output_tokens > 0) ||
    (data.max_tokens !== undefined && data.max_tokens > 0) ||
    (data.max_reasoning_tokens !== undefined && data.max_reasoning_tokens > 0) ||
    (data.default_reasoning_effort && data.default_reasoning_effort.trim().length > 0) ||
    (data.quantization && data.quantization.trim().length > 0) ||
    (data.hugging_face_id && data.hugging_face_id.trim().length > 0) ||
    (data.input_modalities && data.input_modalities.length > 0) ||
    (data.output_modalities && data.output_modalities.length > 0) ||
    (data.supported_features && data.supported_features.length > 0) ||
    (data.supported_sampling_parameters && data.supported_sampling_parameters.length > 0) ||
    (data.supported_reasoning_efforts && data.supported_reasoning_efforts.length > 0);
  const tiersHaveCacheRead = Boolean(data.tiers?.some((t) => t.cached_input_price && t.cached_input_price > 0));
  // Tiers can reprice embedding modalities above their thresholds; each row then carries its complete block.
  const tiersHaveEmbedding = Boolean(data.tiers?.some((t) => t.embedding_pricing));

  return (
    <div className="space-y-5">
      {/* General model metadata */}
      {hasMetadata && (
        <PricingSection title={tr('model_profile', 'Model Profile')} icon="profile">
          <div className="space-y-3">
            {data.description && data.description.trim().length > 0 && (
              <div className="rounded-lg border bg-muted/30 p-3 text-sm leading-relaxed text-foreground/90">{data.description}</div>
            )}

            <PriceGrid>
              {data.context_length !== undefined && data.context_length > 0 && (
                <div className="rounded-lg border bg-muted/30 p-3">
                  <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                    {tr('context_length', 'Context Length')}
                  </div>
                  <div className="mt-1 text-lg font-semibold tabular-nums">{formatTokenCountFull(data.context_length)}</div>
                </div>
              )}
              {data.max_output_tokens !== undefined && data.max_output_tokens > 0 && (
                <div className="rounded-lg border bg-muted/30 p-3">
                  <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                    {tr('max_output_tokens', 'Max Output Tokens')}
                  </div>
                  <div className="mt-1 text-lg font-semibold tabular-nums">{formatTokenCountFull(data.max_output_tokens)}</div>
                </div>
              )}
              {data.max_tokens !== undefined && data.max_tokens > 0 && (
                <div className="rounded-lg border bg-muted/30 p-3">
                  <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                    {tr('max_tokens', 'Max Tokens')}
                  </div>
                  <div className="mt-1 text-lg font-semibold tabular-nums">{formatTokenCountFull(data.max_tokens)}</div>
                </div>
              )}
              {data.max_reasoning_tokens !== undefined && data.max_reasoning_tokens > 0 && (
                <div className="rounded-lg border bg-muted/30 p-3">
                  <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                    {tr('max_reasoning_tokens', 'Max Reasoning Tokens')}
                  </div>
                  <div className="mt-1 text-lg font-semibold tabular-nums">{formatTokenCountFull(data.max_reasoning_tokens)}</div>
                </div>
              )}
              {data.default_reasoning_effort && data.default_reasoning_effort.trim().length > 0 && (
                <div className="rounded-lg border bg-muted/30 p-3">
                  <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                    {tr('default_reasoning_effort', 'Default Reasoning Effort')}
                  </div>
                  <div className="mt-1 text-lg font-semibold tabular-nums capitalize">{data.default_reasoning_effort}</div>
                </div>
              )}
              {data.quantization && data.quantization.trim().length > 0 && (
                <div className="rounded-lg border bg-muted/30 p-3">
                  <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                    {tr('quantization', 'Quantization')}
                  </div>
                  <div className="mt-1 text-lg font-semibold tabular-nums">{data.quantization}</div>
                </div>
              )}
            </PriceGrid>

            {data.hugging_face_id && data.hugging_face_id.trim().length > 0 && (
              <div className="rounded-lg border bg-muted/30 p-3">
                <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                  {tr('hugging_face_id', 'HuggingFace ID')}
                </div>
                <div className="mt-1 font-mono text-xs break-all">{data.hugging_face_id}</div>
              </div>
            )}

            {(data.input_modalities && data.input_modalities.length > 0) ||
            (data.output_modalities && data.output_modalities.length > 0) ||
            (data.supported_features && data.supported_features.length > 0) ||
            (data.supported_sampling_parameters && data.supported_sampling_parameters.length > 0) ||
            (data.supported_reasoning_efforts && data.supported_reasoning_efforts.length > 0) ? (
              <div className="space-y-2">
                {data.input_modalities && data.input_modalities.length > 0 && (
                  <TagRow label={tr('input_modalities', 'Input Modalities')} values={data.input_modalities} />
                )}
                {data.output_modalities && data.output_modalities.length > 0 && (
                  <TagRow label={tr('output_modalities', 'Output Modalities')} values={data.output_modalities} />
                )}
                {data.supported_features && data.supported_features.length > 0 && (
                  <TagRow label={tr('supported_features', 'Supported Features')} values={data.supported_features} />
                )}
                {data.supported_reasoning_efforts && data.supported_reasoning_efforts.length > 0 && (
                  <TagRow
                    label={tr('supported_reasoning_efforts', 'Supported Reasoning Efforts')}
                    values={data.supported_reasoning_efforts}
                  />
                )}
                {data.supported_sampling_parameters && data.supported_sampling_parameters.length > 0 && (
                  <TagRow
                    label={tr('supported_sampling_parameters', 'Supported Sampling Parameters')}
                    values={data.supported_sampling_parameters}
                  />
                )}
              </div>
            ) : null}
          </div>
        </PricingSection>
      )}

      <CurrentTariffNotice selection={tariffSelection} tr={tr} />

      {/* Text token pricing — hidden for flat per-call and per-page billing models */}
      {!data.per_call_pricing && !data.per_page_pricing && (
        <PricingSection title={tr('text_tokens', 'Text Token Pricing')} icon="text">
          <PriceGrid>
            <PriceCell label={tr('input', 'Input')} sublabel={tr('per_1m', 'per 1M tokens')} value={data.input_price} tr={tr} />
            <PriceCell label={tr('output', 'Output')} sublabel={tr('per_1m', 'per 1M tokens')} value={data.output_price} tr={tr} />
          </PriceGrid>
        </PricingSection>
      )}

      {/* Per-call pricing — flat per-invocation billing (e.g. rerank) */}
      {data.per_call_pricing &&
      (data.per_call_pricing.usd_per_thousand_calls !== undefined || data.per_call_pricing.usd_per_call !== undefined) ? (
        <PricingSection title={tr('per_call_pricing', 'Per-Call Pricing')} icon="text">
          <PriceGrid>
            {data.per_call_pricing.usd_per_thousand_calls !== undefined && (
              <PriceCell
                label={tr('base_rate', 'Base Rate')}
                sublabel={tr('per_1k_calls', 'per 1K calls')}
                value={data.per_call_pricing.usd_per_thousand_calls}
                tr={tr}
                raw
              />
            )}
            {data.per_call_pricing.usd_per_call !== undefined && (
              <PriceCell
                label={tr('per_call_label', 'Per Call')}
                sublabel={tr('per_call', 'per call')}
                value={data.per_call_pricing.usd_per_call}
                tr={tr}
                raw
              />
            )}
          </PriceGrid>
        </PricingSection>
      ) : null}

      {/* Per-page pricing — flat per-processed-page billing (e.g. OCR) */}
      <PerPagePricingSection pricing={data.per_page_pricing} tr={tr} />

      {/* Cache pricing */}
      {hasCache && (
        <PricingSection title={tr('cache_pricing', 'Cache Pricing')} icon="cache">
          <PriceGrid>
            {data.cached_input_price !== undefined && data.cached_input_price !== data.input_price && (
              <PriceCell
                label={tr('cached_read', 'Cache Read')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={data.cached_input_price}
                tr={tr}
              />
            )}
            {data.cache_write_5m_price !== undefined && data.cache_write_5m_price > 0 && (
              <PriceCell
                label={tr('cache_write_5m', '5-min Cache Write')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={data.cache_write_5m_price}
                tr={tr}
              />
            )}
            {data.cache_write_1h_price !== undefined && data.cache_write_1h_price > 0 && (
              <PriceCell
                label={tr('cache_write_1h', '1-hour Cache Write')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={data.cache_write_1h_price}
                tr={tr}
              />
            )}
          </PriceGrid>
        </PricingSection>
      )}

      <ModelPricingWindows
        windows={source.time_windows}
        snapshot={windowSnapshot}
        activeWindowName={source.active_time_window}
        embeddingPricing={(source.inactive_base_pricing ?? source).embedding_pricing}
        tr={tr}
        locale={locale}
      />

      {/* Tiered pricing */}
      {data.tiers && data.tiers.length > 0 && (
        <PricingSection title={tr('tiered_pricing', 'Tiered Pricing')} icon="tiers">
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead>
                <tr className="border-b text-muted-foreground">
                  <th className="text-left py-2 pr-3 font-medium">{tr('tier_threshold', 'Threshold')}</th>
                  <th className="text-left py-2 px-3 font-medium">{tr('input', 'Input')}</th>
                  <th className="text-left py-2 px-3 font-medium">{tr('output', 'Output')}</th>
                  {tiersHaveCacheRead && <th className="text-left py-2 pl-3 font-medium">{tr('cached_read', 'Cache Read')}</th>}
                  {hasTierCacheWrite5m && <th className="text-left py-2 px-3 font-medium">{tr('cache_write_5m', '5-min Cache Write')}</th>}
                  {hasTierCacheWrite1h && <th className="text-left py-2 px-3 font-medium">{tr('cache_write_1h', '1-hour Cache Write')}</th>}
                  {tiersHaveEmbedding && <th className="text-left py-2 pl-3 font-medium">{tr('tier_embedding', 'Embedding')}</th>}
                </tr>
              </thead>
              <tbody>
                {/* Base tier */}
                <tr className="border-b border-dashed">
                  <td className="py-2 pr-3">
                    <Badge variant="secondary" className="text-xs">
                      {tr('base_tier', 'Base')}
                    </Badge>
                  </td>
                  <td className="py-2 px-3 font-mono text-sm">{formatUsd(data.input_price)}</td>
                  <td className="py-2 px-3 font-mono text-sm">{formatUsd(data.output_price)}</td>
                  {tiersHaveCacheRead && (
                    <td className="py-2 pl-3 font-mono text-sm">{formatUsd(data.cached_input_price ?? data.input_price)}</td>
                  )}
                  {hasTierCacheWrite5m && (
                    <td className="py-2 px-3 font-mono">
                      {data.cache_write_5m_price === undefined ? '-' : formatUsd(data.cache_write_5m_price)}
                    </td>
                  )}
                  {hasTierCacheWrite1h && (
                    <td className="py-2 px-3 font-mono">
                      {data.cache_write_1h_price === undefined ? '-' : formatUsd(data.cache_write_1h_price)}
                    </td>
                  )}
                  {tiersHaveEmbedding && (
                    <td className="py-2 pl-3 font-mono text-sm">
                      <TierEmbeddingPrices pricing={data.embedding_pricing} reference={data.embedding_pricing} tr={tr} />
                    </td>
                  )}
                </tr>
                {data.tiers.map((tier, i) => (
                  <tr key={i} className="border-b border-dashed last:border-0">
                    <td className="py-2 pr-3">
                      <Badge variant="outline" className="text-xs">
                        {formatTierThreshold(tier, tr('input', 'Input'), tr('output', 'Output'))}
                      </Badge>
                    </td>
                    <td className="py-2 px-3 font-mono text-sm">{formatUsd(tier.input_price)}</td>
                    <td className="py-2 px-3 font-mono text-sm">{formatUsd(tier.output_price)}</td>
                    {tiersHaveCacheRead && (
                      <td className="py-2 pl-3 font-mono text-sm">{tier.cached_input_price ? formatUsd(tier.cached_input_price) : '-'}</td>
                    )}
                    {hasTierCacheWrite5m && (
                      <td className="py-2 px-3 font-mono">
                        {tier.cache_write_5m_price === undefined ? '-' : formatUsd(tier.cache_write_5m_price)}
                      </td>
                    )}
                    {hasTierCacheWrite1h && (
                      <td className="py-2 px-3 font-mono">
                        {tier.cache_write_1h_price === undefined ? '-' : formatUsd(tier.cache_write_1h_price)}
                      </td>
                    )}
                    {tiersHaveEmbedding && (
                      <td className="py-2 pl-3 font-mono text-sm">
                        <TierEmbeddingPrices pricing={tier.embedding_pricing} reference={data.embedding_pricing} tr={tr} />
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </PricingSection>
      )}

      {/* Image pricing */}
      {data.image_pricing && (
        <PricingSection title={tr('image_pricing', 'Image Pricing')} icon="image">
          {data.image_pricing.price_per_image_usd !== undefined && data.image_pricing.price_per_image_usd > 0 && (
            <div className="mb-3">
              <PriceGrid>
                <PriceCell
                  label={tr('base_price', 'Base Price')}
                  sublabel={tr('per_image', 'per image')}
                  value={data.image_pricing.price_per_image_usd}
                  tr={tr}
                  raw
                />
              </PriceGrid>
            </div>
          )}
          <div className="flex flex-wrap gap-2 mb-3">
            {data.image_pricing.default_size && (
              <Badge variant="secondary" className="text-xs">
                {tr('default_size', 'Default')}: {data.image_pricing.default_size}
              </Badge>
            )}
            {data.image_pricing.default_quality && (
              <Badge variant="secondary" className="text-xs">
                {tr('default_quality', 'Quality')}: {data.image_pricing.default_quality}
              </Badge>
            )}
            {data.image_pricing.min_images !== undefined && data.image_pricing.min_images > 0 && (
              <Badge variant="outline" className="text-xs">
                {tr('min_images', 'Min')}: {data.image_pricing.min_images}
              </Badge>
            )}
            {data.image_pricing.max_images !== undefined && data.image_pricing.max_images > 0 && (
              <Badge variant="outline" className="text-xs">
                {tr('max_images', 'Max')}: {data.image_pricing.max_images}
              </Badge>
            )}
          </div>

          {/* Quality x Size multiplier matrix */}
          {data.image_pricing.quality_size_multipliers && Object.keys(data.image_pricing.quality_size_multipliers).length > 0 && (
            <MultiplierMatrix
              data={data.image_pricing.quality_size_multipliers}
              basePrice={data.image_pricing.price_per_image_usd}
              rowLabel={tr('quality', 'Quality')}
              colLabel={tr('size', 'Size')}
            />
          )}

          {/* Simple size multipliers (when no quality matrix) */}
          {!data.image_pricing.quality_size_multipliers &&
            data.image_pricing.size_multipliers &&
            Object.keys(data.image_pricing.size_multipliers).length > 0 && (
              <SimpleMultiplierTable
                data={data.image_pricing.size_multipliers}
                basePrice={data.image_pricing.price_per_image_usd}
                label={tr('size', 'Size')}
                tr={tr}
              />
            )}

          {/* Simple quality multipliers */}
          {!data.image_pricing.quality_size_multipliers &&
            data.image_pricing.quality_multipliers &&
            Object.keys(data.image_pricing.quality_multipliers).length > 0 && (
              <SimpleMultiplierTable
                data={data.image_pricing.quality_multipliers}
                basePrice={data.image_pricing.price_per_image_usd}
                label={tr('quality', 'Quality')}
                tr={tr}
              />
            )}
        </PricingSection>
      )}

      {/* Video pricing */}
      {data.video_pricing && (
        <PricingSection title={tr('video_pricing', 'Video Pricing')} icon="video">
          <PriceGrid>
            <PriceCell
              label={tr('base_rate', 'Base Rate')}
              sublabel={tr('per_second', 'per second')}
              value={data.video_pricing.per_second_usd}
              tr={tr}
              raw
            />
            {data.video_pricing.input_image_usd !== undefined && data.video_pricing.input_image_usd > 0 && (
              <PriceCell
                label={tr('input', 'Input')}
                sublabel={tr('per_image', 'per image')}
                value={data.video_pricing.input_image_usd}
                tr={tr}
                raw
              />
            )}
          </PriceGrid>
          {data.video_pricing.base_resolution && (
            <div className="mt-2">
              <Badge variant="secondary" className="text-xs">
                {tr('base_resolution', 'Base Resolution')}: {data.video_pricing.base_resolution}
              </Badge>
            </div>
          )}
          {data.video_pricing.resolution_multipliers && Object.keys(data.video_pricing.resolution_multipliers).length > 0 && (
            <div className="mt-3">
              <SimpleMultiplierTable
                data={data.video_pricing.resolution_multipliers}
                basePrice={data.video_pricing.per_second_usd}
                label={tr('resolution', 'Resolution')}
                tr={tr}
                unit={tr('per_second', 'per second')}
              />
            </div>
          )}
        </PricingSection>
      )}

      {/* Audio pricing */}
      {data.audio_pricing && (
        <PricingSection title={tr('audio_pricing', 'Audio Pricing')} icon="audio">
          <PriceGrid>
            <AudioTariffDetails pricing={data.audio_pricing} />
            {data.audio_pricing.usd_per_second !== undefined && data.audio_pricing.usd_per_second > 0 && (
              <PriceCell
                label={tr('base_rate', 'Base Rate')}
                sublabel={tr('per_second', 'per second')}
                value={data.audio_pricing.usd_per_second}
                tr={tr}
                raw
              />
            )}
            {data.audio_pricing.prompt_token_ratio !== undefined && data.audio_pricing.prompt_token_ratio > 0 && (
              <div className="rounded-lg border bg-muted/30 p-3">
                <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                  {tr('prompt_ratio', 'Prompt Ratio')}
                </div>
                <div className="mt-1 text-lg font-semibold tabular-nums">{fmtNum(data.audio_pricing.prompt_token_ratio)}x</div>
              </div>
            )}
            {data.audio_pricing.completion_token_ratio !== undefined && data.audio_pricing.completion_token_ratio > 0 && (
              <div className="rounded-lg border bg-muted/30 p-3">
                <div className="text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">
                  {tr('completion_ratio', 'Completion Ratio')}
                </div>
                <div className="mt-1 text-lg font-semibold tabular-nums">{fmtNum(data.audio_pricing.completion_token_ratio)}x</div>
              </div>
            )}
          </PriceGrid>
          {(data.audio_pricing.prompt_tokens_per_second || data.audio_pricing.completion_tokens_per_second) && (
            <div className="mt-2 flex flex-wrap gap-2">
              {data.audio_pricing.prompt_tokens_per_second !== undefined && data.audio_pricing.prompt_tokens_per_second > 0 && (
                <Badge variant="outline" className="text-xs">
                  {tr('prompt_tps', 'Prompt')}: {fmtNum(data.audio_pricing.prompt_tokens_per_second)} tok/s
                </Badge>
              )}
              {data.audio_pricing.completion_tokens_per_second !== undefined && data.audio_pricing.completion_tokens_per_second > 0 && (
                <Badge variant="outline" className="text-xs">
                  {tr('completion_tps', 'Completion')}: {fmtNum(data.audio_pricing.completion_tokens_per_second)} tok/s
                </Badge>
              )}
            </div>
          )}
        </PricingSection>
      )}

      {/* Embedding pricing */}
      {data.embedding_pricing && (
        <PricingSection title={tr('embedding_pricing', 'Embedding Pricing')} icon="embedding">
          <PriceGrid>
            {data.embedding_pricing.text_token_price !== undefined && data.embedding_pricing.text_token_price > 0 && (
              <PriceCell
                label={tr('text', 'Text')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={data.embedding_pricing.text_token_price}
                tr={tr}
              />
            )}
            {data.embedding_pricing.image_token_price !== undefined && data.embedding_pricing.image_token_price > 0 && (
              <PriceCell
                label={tr('image', 'Image')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={data.embedding_pricing.image_token_price}
                tr={tr}
              />
            )}
            {data.embedding_pricing.audio_token_price !== undefined && data.embedding_pricing.audio_token_price > 0 && (
              <PriceCell
                label={tr('audio', 'Audio')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={data.embedding_pricing.audio_token_price}
                tr={tr}
              />
            )}
            {data.embedding_pricing.video_token_price !== undefined && data.embedding_pricing.video_token_price > 0 && (
              <PriceCell
                label={tr('video', 'Video')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={data.embedding_pricing.video_token_price}
                tr={tr}
              />
            )}
            {data.embedding_pricing.document_token_price !== undefined && data.embedding_pricing.document_token_price > 0 && (
              <PriceCell
                label={tr('document', 'Document')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={data.embedding_pricing.document_token_price}
                tr={tr}
              />
            )}
          </PriceGrid>
          {/* Direct per-unit pricing */}
          {(data.embedding_pricing.usd_per_image ||
            data.embedding_pricing.usd_per_audio_second ||
            data.embedding_pricing.usd_per_video_frame ||
            data.embedding_pricing.usd_per_document_page) && (
            <>
              <Separator className="my-3" />
              <PriceGrid>
                {data.embedding_pricing.usd_per_image !== undefined && data.embedding_pricing.usd_per_image > 0 && (
                  <PriceCell label={tr('per_image_unit', 'Per Image')} value={data.embedding_pricing.usd_per_image} tr={tr} raw />
                )}
                {data.embedding_pricing.usd_per_audio_second !== undefined && data.embedding_pricing.usd_per_audio_second > 0 && (
                  <PriceCell label={tr('per_audio_sec', 'Per Audio Sec')} value={data.embedding_pricing.usd_per_audio_second} tr={tr} raw />
                )}
                {data.embedding_pricing.usd_per_video_frame !== undefined && data.embedding_pricing.usd_per_video_frame > 0 && (
                  <PriceCell
                    label={tr('per_video_frame', 'Per Video Frame')}
                    value={data.embedding_pricing.usd_per_video_frame}
                    tr={tr}
                    raw
                  />
                )}
                {data.embedding_pricing.usd_per_document_page !== undefined && data.embedding_pricing.usd_per_document_page > 0 && (
                  <PriceCell label={tr('per_doc_page', 'Per Doc Page')} value={data.embedding_pricing.usd_per_document_page} tr={tr} raw />
                )}
              </PriceGrid>
            </>
          )}
        </PricingSection>
      )}
    </div>
  );
}

// ---- Reusable sub-components ----

function TagRow({ label, values }: { label: string; values: string[] }) {
  const normalized = values.map((value) => value.trim()).filter((value, idx, arr) => value.length > 0 && arr.indexOf(value) === idx);
  if (normalized.length === 0) {
    return null;
  }
  return (
    <div className="rounded-lg border bg-muted/20 p-2.5">
      <div className="mb-2 text-[11px] font-semibold uppercase tracking-widest text-muted-foreground">{label}</div>
      <div className="flex flex-wrap gap-1.5">
        {normalized.map((value) => (
          <Badge key={value} variant="outline" className="font-mono text-[11px]">
            {value}
          </Badge>
        ))}
      </div>
    </div>
  );
}

function MultiplierMatrix({
  data,
  basePrice,
  rowLabel,
  colLabel,
}: {
  data: Record<string, Record<string, number>>;
  basePrice?: number;
  rowLabel: string;
  colLabel: string;
}) {
  const qualities = Object.keys(data);
  const allSizes = new Set<string>();
  qualities.forEach((q) => Object.keys(data[q]).forEach((s) => allSizes.add(s)));
  const sizes = Array.from(allSizes);

  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <thead>
          <tr className="border-b text-muted-foreground">
            <th className="text-left py-2 pr-3 font-medium">{`${rowLabel} \\ ${colLabel}`}</th>
            {sizes.map((s) => (
              <th key={s} className="text-center py-2 px-2 font-medium font-mono text-xs">
                {s}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {qualities.map((q) => (
            <tr key={q} className="border-b border-dashed last:border-0">
              <td className="py-2 pr-3 capitalize font-medium">{q}</td>
              {sizes.map((s) => {
                const multiplier = data[q]?.[s];
                const price = basePrice && multiplier ? basePrice * multiplier : undefined;
                return (
                  <td key={s} className="text-center py-2 px-2 font-mono text-sm">
                    {multiplier !== undefined ? (
                      <div>
                        <div>{price !== undefined ? formatUsdRaw(price) : `${fmtNum(multiplier)}x`}</div>
                        {multiplier !== 1 && <div className="text-[10px] text-muted-foreground">{fmtNum(multiplier)}x</div>}
                      </div>
                    ) : (
                      <span className="text-muted-foreground">-</span>
                    )}
                  </td>
                );
              })}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function SimpleMultiplierTable({
  data,
  basePrice,
  label,
  tr,
  unit: _unit,
}: {
  data: Record<string, number>;
  basePrice?: number;
  label: string;
  tr: TrFn;
  unit?: string;
}) {
  const entries = Object.entries(data).sort(([, a], [, b]) => a - b);
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <thead>
          <tr className="border-b text-muted-foreground">
            <th className="text-left py-1.5 pr-3 font-medium">{label}</th>
            <th className="text-right py-1.5 px-3 font-medium">{tr('multiplier', 'Multiplier')}</th>
            {basePrice !== undefined && basePrice > 0 && <th className="text-right py-1.5 pl-3 font-medium">{tr('price', 'Price')}</th>}
          </tr>
        </thead>
        <tbody>
          {entries.map(([key, multiplier]) => (
            <tr key={key} className="border-b border-dashed last:border-0">
              <td className="py-1.5 pr-3 font-mono text-xs">{key}</td>
              <td className="text-right py-1.5 px-3 font-mono text-sm">{fmtNum(multiplier)}x</td>
              {basePrice !== undefined && basePrice > 0 && (
                <td className="text-right py-1.5 pl-3 font-mono text-sm">{formatUsdRaw(basePrice * multiplier)}</td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// ---- Formatting helpers ----

/** Round any number to at most 4 decimal places, stripping trailing zeros. */
function fmtNum(n: number): string {
  return parseFloat(n.toFixed(4)).toString();
}

function formatTokenCountFull(count: number): string {
  return count.toLocaleString();
}
