import { cleanup, render, screen, within } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('@/hooks/useResponsive', () => ({ useResponsive: () => ({ isMobile: false }) }));
vi.mock('@/components/ui/dialog', () => {
  /** Dialog renders its children only while the tested modal is open. */
  const Dialog = ({ open, children }: { open: boolean; children: ReactNode }) => (open ? <div role="dialog">{children}</div> : null);
  /** Container keeps dialog primitives' content for assertions. */
  const Container = ({ children }: { children: ReactNode }) => <div>{children}</div>;
  return { Dialog, DialogContent: Container, DialogHeader: Container, DialogTitle: Container, DialogDescription: Container };
});
vi.mock('@/components/ui/copy-button', () => ({
  /** CopyButton is inert in these rendering tests. */
  CopyButton: () => <button type="button">copy</button>,
}));

import { ModelPricingModal, type ModelDisplayData } from './ModelPricingModal';
import { mergeEmbeddingPricing, tierEmbeddingPriceItems } from './tier-embedding';

// GET /api/models/display entries captured from the relay parity suite for gemini-embedding-2 on a
// Gemini OpenAI-compatible channel whose entry states its own tier over the inherited embedding block:
// above 2000 input tokens every inherited modality price is floored at the tier's $1/M input price.
const baseEmbedding = {
  text_token_price: 0.2,
  image_token_price: 0.45,
  audio_token_price: 6.5,
  video_token_price: 12,
  usd_per_image: 0.00012,
  usd_per_audio_second: 0.00016,
  usd_per_video_frame: 0.00079,
};
const tierEmbedding = { ...baseEmbedding, text_token_price: 1, image_token_price: 1 };
const tieredEntry: ModelDisplayData = {
  input_price: 0.2,
  cached_input_price: 0.2,
  output_price: 0.2,
  context_length: 8192,
  tiers: [{ input_price: 1, output_price: 1, input_token_threshold: 2000, embedding_pricing: tierEmbedding }],
  embedding_pricing: baseEmbedding,
};
const windowedEntry: ModelDisplayData = {
  ...tieredEntry,
  time_windows: [
    {
      name: 'always',
      timezone: 'UTC',
      ranges: [{ start: '00:00', end: '00:00' }],
      overlay: {
        input_price: 3,
        output_price: 3,
        tiers: [{ input_price: 1, output_price: 1, input_token_threshold: 2000, embedding_pricing: tierEmbedding }],
        embedding_pricing: { ...baseEmbedding, text_token_price: 3, image_token_price: 3 },
      },
    },
  ],
  active_time_window: 'always',
};

/** renderModal renders the real pricing modal for one displayed entry. */
function renderModal(data: ModelDisplayData) {
  return render(<ModelPricingModal open onOpenChange={() => {}} modelName="gemini-embedding-2" data={data} channelName="gemini" />);
}

/** tierTable returns the tiered pricing table rendered under the "Tiered Pricing" heading. */
function tierTable(): HTMLTableElement {
  const heading = screen.getByRole('heading', { name: 'Tiered Pricing' });
  const table = heading.parentElement?.parentElement?.querySelector('table');
  expect(table).toBeTruthy();
  return table as HTMLTableElement;
}

/** rowText returns the whitespace-normalised text of every body row. */
function rowText(table: HTMLTableElement): string[] {
  return Array.from(table.querySelectorAll('tbody tr')).map((row) => (row.textContent ?? '').replace(/\s+/g, ' ').trim());
}

describe('tier embedding prices', () => {
  afterEach(cleanup);

  it('shows the embedding block billing applies above each tier threshold', () => {
    renderModal(tieredEntry);
    const table = tierTable();
    expect(within(table).getByRole('columnheader', { name: 'Embedding' })).toBeInTheDocument();
    const [base, tier] = rowText(table);
    expect(base).toContain('Image $0.45');
    expect(base).toContain('Text $0.2');
    expect(tier).toContain('Image $1.00');
    expect(tier).toContain('Text $1.00');
    expect(tier).toContain('Video $12.00');
    // Per-unit prices equal to the base block are not repeated in tier rows.
    expect(tier).not.toContain('Per Image');
  });

  it('omits the embedding column for tiers without embedding prices', () => {
    renderModal({ input_price: 1, output_price: 2, tiers: [{ input_price: 2, output_price: 4, input_token_threshold: 128000 }] });
    expect(within(tierTable()).queryByRole('columnheader', { name: 'Embedding' })).not.toBeInTheDocument();
  });

  it('shows the window embedding overlay and the window tiers embedding block', () => {
    renderModal(windowedEntry);
    const windowCard = screen.getByText('always').closest('[aria-current]') as HTMLElement;
    expect(windowCard).toBeTruthy();
    const text = (windowCard.textContent ?? '').replace(/\s+/g, ' ');
    expect(text).toContain('Embedding Pricing');
    expect(text).toContain('Image $3.00');
    const windowTable = windowCard.querySelector('table') as HTMLTableElement;
    expect(within(windowTable).getByRole('columnheader', { name: 'Embedding' })).toBeInTheDocument();
    expect(rowText(windowTable)[0]).toContain('Image $1.00');
  });
});

describe('tier embedding helpers', () => {
  const tr = (_key: string, fallback: string) => fallback;

  it('merges only the priced fields of a sparse overlay', () => {
    expect(mergeEmbeddingPricing(baseEmbedding, { image_token_price: 3, text_token_price: 0 })).toEqual({
      ...baseEmbedding,
      image_token_price: 3,
    });
    expect(mergeEmbeddingPricing(undefined, { image_token_price: 3 })).toEqual({ image_token_price: 3 });
    expect(mergeEmbeddingPricing(baseEmbedding, undefined)).toBe(baseEmbedding);
  });

  it('lists per-unit prices only when they differ from the reference block', () => {
    const labels = (items: { label: string }[]) => items.map((item) => item.label);
    expect(labels(tierEmbeddingPriceItems(tierEmbedding, baseEmbedding, tr))).toEqual(['Text', 'Image', 'Audio', 'Video']);
    expect(labels(tierEmbeddingPriceItems({ ...tierEmbedding, usd_per_image: 0.001 }, baseEmbedding, tr))).toEqual([
      'Text',
      'Image',
      'Audio',
      'Video',
      'Per Image',
    ]);
    expect(tierEmbeddingPriceItems(undefined, baseEmbedding, tr)).toEqual([]);
  });
});
