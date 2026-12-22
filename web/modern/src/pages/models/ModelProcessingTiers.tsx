import { Badge } from '@/components/ui/badge';
import { formatCompactNumber } from '@/lib/number-format';
import { processingTierLabel, processingTierRequestParameters } from '@/lib/processing-tier';
import { useId } from 'react';
import type { ServiceTierData } from './ModelPricingModal';
import { formatInstant, type TrFn } from './pricing-format';
import { PricingSection, SimpleMultiplierTable } from './PricingPrimitives';
import { TierPriceTable } from './TierPriceTable';

/**
 * ModelProcessingTiers lists the provider processing tiers of a model with the prices billed when a
 * request uses them. Every price already includes the tier's multiplier.
 * Parameters: tiers is the server's list in display order; tr and locale localize labels and dates.
 * Returns: the section, or null when the model sells only standard processing.
 */
export function ModelProcessingTiers({ tiers, tr, locale }: { tiers?: ServiceTierData[]; tr: TrFn; locale: string }) {
  if (!tiers?.length) return null;
  return (
    <PricingSection title={tr('processing_tiers', 'Processing Tiers')} icon="processing">
      <p className="mb-3 text-xs text-muted-foreground">
        {tr(
          'processing_tiers_note',
          'A request that uses one of these tiers is billed at the prices listed here instead of the standard prices. All prices are in USD per 1M tokens and already include the multiplier.'
        )}
      </p>
      <div className="space-y-3">
        {tiers.map((tier) => (
          <ProcessingTierCard key={tier.tier} tier={tier} tr={tr} locale={locale} />
        ))}
      </div>
    </PricingSection>
  );
}

/**
 * ProcessingTierCard renders one processing tier: how a request selects it, its prices by context
 * threshold, whether the threshold prices are estimates, and a published future price change.
 * Parameters: tier is the server's tier tariff; tr and locale localize labels and dates.
 * Returns: the card, labelled by the tier name.
 */
function ProcessingTierCard({ tier, tr, locale }: { tier: ServiceTierData; tr: TrFn; locale: string }) {
  const titleId = useId();
  const label = processingTierLabel(tier.tier, tr);
  const requestParameters = processingTierRequestParameters(tier.tier);
  const contextEstimated = Boolean(tier.context_tiers_unpriced && tier.tiers?.length);
  return (
    <div role="group" aria-labelledby={titleId} className="rounded-lg border bg-muted/20 p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 id={titleId} className="text-sm font-medium">
          {label}
        </h4>
        <Badge variant="secondary" className="text-xs">
          {`${tr('multiplier', 'Multiplier')}: ${formatCompactNumber(tier.multiplier)}x`}
        </Badge>
      </div>
      {requestParameters.length > 0 && (
        <p className="mt-1.5 flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
          <span>{tr('processing_tier_request', 'Request parameter')}:</span>
          {requestParameters.map((parameter) => (
            <code key={parameter} className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-foreground/80">
              {parameter}
            </code>
          ))}
        </p>
      )}
      <div className="mt-2">
        <TierPriceTable
          base={tier}
          tiers={tier.tiers}
          caption={tr('processing_tier_prices', 'Prices of the {{tier}} tier', { tier: label })}
          showBaseCachePrices
          estimatedTiers={contextEstimated}
          tr={tr}
        />
      </div>
      {contextEstimated && (
        <p className="mt-2 text-xs text-muted-foreground">
          {tr(
            'processing_tier_estimate_note',
            'The provider publishes no price above the long-context threshold for this tier. Requests above it are billed at the prices marked as estimates.'
          )}
        </p>
      )}
      {tier.changes_at && tier.changed_multiplier !== undefined && tier.changed_multiplier > 0 && (
        <p className="mt-2 text-xs font-medium text-foreground/90">
          {tr('processing_tier_change', 'Published price change: from {{date}}, the multiplier is {{multiplier}}x.', {
            date: formatInstant(tier.changes_at, locale),
            multiplier: formatCompactNumber(tier.changed_multiplier),
          })}
        </p>
      )}
    </div>
  );
}

/**
 * RegionalProcessing explains the location factors of a model's token prices.
 * Parameters: residencyMultiplier is the factor of the channel's regional endpoint, already included
 * in every shown price; geoMultipliers maps an inference location a request can ask for to the
 * factor billed then, not included in any shown price; tr translates labels.
 * Returns: the section, or null when no location changes the price.
 */
export function RegionalProcessing({
  residencyMultiplier,
  geoMultipliers,
  tr,
}: {
  residencyMultiplier?: number;
  geoMultipliers?: Record<string, number>;
  tr: TrFn;
}) {
  const hasResidency = residencyMultiplier !== undefined && residencyMultiplier > 0 && residencyMultiplier !== 1;
  const hasGeo = Boolean(geoMultipliers && Object.keys(geoMultipliers).length > 0);
  if (!hasResidency && !hasGeo) return null;
  return (
    <PricingSection title={tr('regional_processing', 'Regional Processing')} icon="region">
      <div className="space-y-3">
        {hasResidency && (
          <p className="text-sm text-foreground/90">
            {tr(
              'residency_note',
              'This channel uses a regional endpoint. Every price shown already includes its {{multiplier}}x regional multiplier.',
              { multiplier: formatCompactNumber(residencyMultiplier) }
            )}
          </p>
        )}
        {geoMultipliers && hasGeo && (
          <div>
            <p className="mb-2 text-sm text-foreground/90">
              {tr(
                'geo_note',
                'All token prices are multiplied by this factor when a request asks for inference in the location. The prices shown do not include it.'
              )}
            </p>
            <SimpleMultiplierTable data={geoMultipliers} label={tr('inference_location', 'Inference location')} tr={tr} />
          </div>
        )}
      </div>
    </PricingSection>
  );
}
