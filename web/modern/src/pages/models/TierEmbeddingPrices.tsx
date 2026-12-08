import type { EmbeddingPricingData } from './ModelPricingModal';
import type { TrFn } from './pricing-format';
import { tierEmbeddingPriceItems } from './tier-embedding';

/** TierEmbeddingPrices renders one tier row's embedding prices as a compact list, or a dash when none are priced. */
export function TierEmbeddingPrices({
  pricing,
  reference,
  tr,
}: {
  pricing: EmbeddingPricingData | undefined;
  reference: EmbeddingPricingData | undefined;
  tr: TrFn;
}) {
  const items = tierEmbeddingPriceItems(pricing, reference, tr);
  if (items.length === 0) return <span>-</span>;
  return (
    <ul className="space-y-0.5">
      {items.map((item) => (
        <li key={item.key} className="whitespace-nowrap">
          <span className="font-sans text-muted-foreground">{item.label}</span> {item.value}
        </li>
      ))}
    </ul>
  );
}
