import { render, screen, within } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('@/components/ui/dialog', () => {
  /** Container preserves the content of a desktop dialog primitive for integration assertions. */
  const Container = ({ children }: { children: ReactNode }) => <div>{children}</div>;
  return { Dialog: Container, DialogContent: Container, DialogHeader: Container, DialogTitle: Container, DialogDescription: Container };
});

import en from '@/i18n/locales/en/models.json';
import es from '@/i18n/locales/es/models.json';
import fr from '@/i18n/locales/fr/models.json';
import ja from '@/i18n/locales/ja/models.json';
import zh from '@/i18n/locales/zh/models.json';
import { PricingContent } from './ModelPricingContent';
import { ModelPricingModal, type ModelDisplayData, type ModelDisplayTariffData, type ServiceTierData } from './ModelPricingModal';
import { formatInstant } from './pricing-format';

const LONG_CONTEXT = 272001;
const CHANGES_AT = '2027-03-01T08:00:00Z';

// Prices are deliberately not base times multiplier: the page must show the server's numbers.
const fastTier: ServiceTierData = {
  tier: 'priority',
  multiplier: 2,
  input_price: 16.5,
  cached_input_price: 0.8,
  cache_write_5m_price: 20,
  cache_write_1h_price: 0,
  cache_write_12h_price: 40,
  output_price: 80,
  tiers: [
    {
      input_price: 32,
      cached_input_price: 1.6,
      cache_write_5m_price: 41,
      cache_write_12h_price: 82,
      output_price: 120,
      input_token_threshold: LONG_CONTEXT,
    },
  ],
};

const astra: ModelDisplayData = {
  input_price: 8,
  cached_input_price: 0.4,
  cache_write_5m_price: 10,
  cache_write_12h_price: 20,
  output_price: 40,
  tiers: [
    {
      input_price: 16,
      cached_input_price: 0.8,
      cache_write_5m_price: 20.5,
      cache_write_12h_price: 41,
      output_price: 60,
      input_token_threshold: LONG_CONTEXT,
    },
  ],
  service_tiers: [
    fastTier,
    { tier: 'ultrafast', multiplier: 3, input_price: 24, output_price: 120, changes_at: CHANGES_AT, changed_multiplier: 6 },
    { tier: 'speed:fast', multiplier: 1.7, input_price: 13.6, output_price: 68 },
    { tier: 'reserved-capacity', multiplier: 0.5, input_price: 4, output_price: 20 },
  ],
};

/** renderModel renders the pricing modal for one display payload. */
function renderModel(data: ModelDisplayData) {
  return render(<ModelPricingModal open onOpenChange={() => {}} modelName="gpt-6.2-astra" data={data} channelName="openai" />);
}

/** section returns the card of the pricing section with the given heading. */
function section(title: string): HTMLElement {
  return screen.getByRole('heading', { name: title, level: 3 }).parentElement!.parentElement!;
}

/** tableText returns the header and body texts of the only table inside an element. */
function tableText(container: HTMLElement): string[][] {
  return within(container)
    .getAllByRole('row')
    .map((row) => Array.from(row.children, (cell) => cell.textContent ?? ''));
}

describe('processing tiers', () => {
  it('lists the server prices of a tier by context threshold, including 12-hour cache writes', () => {
    renderModel(astra);
    const fast = within(section('Processing Tiers')).getByRole('group', { name: 'Fast (priority)' });
    expect(within(fast).getByText('Multiplier: 2x')).toBeInTheDocument();
    expect(within(fast).getByText('"service_tier": "fast"')).toBeInTheDocument();
    expect(within(fast).getByText('"service_tier": "priority"')).toBeInTheDocument();
    expect(within(fast).getByRole('table', { name: 'Prices of the Fast (priority) tier' })).toBeInTheDocument();
    // The zero 1-hour price is unpriced, so it gets no column and never reads as free.
    expect(tableText(fast)).toEqual([
      ['Threshold', 'Input', 'Output', 'Cache Read', '5-min Cache Write', '12-hour Cache Write'],
      ['Base', '$16.50', '$80.00', '$0.8', '$20.00', '$40.00'],
      ['Input ≥ 272K', '$32.00', '$120.00', '$1.60', '$41.00', '$82.00'],
    ]);
    expect(within(fast).getAllByRole('columnheader')).toHaveLength(6);
    expect(within(fast).getAllByRole('rowheader')).toHaveLength(2);
  });

  it('names Claude fast speed separately and falls back to the server name of an unknown tier', () => {
    renderModel(astra);
    const tiers = section('Processing Tiers');
    const speed = within(tiers).getByRole('group', { name: 'Fast mode' });
    expect(within(speed).getByText('"speed": "fast"')).toBeInTheDocument();
    expect(within(speed).getByText('Multiplier: 1.7x')).toBeInTheDocument();
    expect(tableText(speed)[1]).toEqual(['Base', '$13.60', '$68.00']);

    const unknown = within(tiers).getByRole('group', { name: 'reserved-capacity' });
    expect(within(unknown).queryByText('Request parameter:')).not.toBeInTheDocument();
    expect(tableText(unknown)[1]).toEqual(['Base', '$4.00', '$20.00']);
  });

  it('marks only the long-context prices of an unpublished tier as estimates and explains them', () => {
    renderModel({
      ...astra,
      service_tiers: [
        { ...fastTier, context_tiers_unpriced: true },
        { ...fastTier, tier: 'flex' },
      ],
    });
    const estimated = within(section('Processing Tiers')).getByRole('group', { name: 'Fast (priority)' });
    const [baseRow, contextRow] = within(estimated).getAllByRole('rowheader');
    expect(baseRow).toHaveTextContent(/^Base$/);
    expect(contextRow).toHaveTextContent('Estimate');
    expect(within(estimated).getByText(/provider publishes no price above the long-context threshold/)).toBeInTheDocument();

    const published = within(section('Processing Tiers')).getByRole('group', { name: 'Flex' });
    expect(within(published).queryByText('Estimate')).not.toBeInTheDocument();
    expect(within(published).queryByText(/publishes no price/)).not.toBeInTheDocument();
  });

  it('announces a published price change with a localized date and keeps the current multiplier', () => {
    renderModel(astra);
    const ultrafast = within(section('Processing Tiers')).getByRole('group', { name: 'Ultrafast' });
    expect(within(ultrafast).getByText('Multiplier: 3x')).toBeInTheDocument();
    expect(ultrafast).toHaveTextContent(`Published price change: from ${formatInstant(CHANGES_AT, 'en')}, the multiplier is 6x.`);
    expect(screen.getAllByText(/Published price change/)).toHaveLength(1);
  });

  it('shows the 12-hour cache write among the cache prices and in the standard tier table', () => {
    renderModel(astra);
    const cache = section('Cache Pricing');
    expect(within(cache).getByText('12-hour Cache Write').parentElement).toHaveTextContent('$20.00');
    expect(tableText(section('Tiered Pricing'))).toEqual([
      ['Threshold', 'Input', 'Output', 'Cache Read', '5-min Cache Write', '12-hour Cache Write'],
      ['Base', '$8.00', '$40.00', '$0.4', '$10.00', '$20.00'],
      ['Input ≥ 272K', '$16.00', '$60.00', '$0.8', '$20.50', '$41.00'],
    ]);
  });

  it('states that a regional multiplier is included and that a location multiplier is not', () => {
    renderModel({ input_price: 5.5, output_price: 27.5, residency_multiplier: 1.1, geo_multipliers: { us: 1.1 } });
    const region = section('Regional Processing');
    expect(region).toHaveTextContent('Every price shown already includes its 1.1x regional multiplier.');
    expect(region).toHaveTextContent('The prices shown do not include it.');
    expect(tableText(region)).toEqual([
      ['Inference location', 'Multiplier'],
      ['us', '1.1x'],
    ]);
    // The notes are informational: the displayed price stays the server's.
    expect(within(section('Text Token Pricing')).getByText('$5.50')).toBeInTheDocument();
    expect(screen.queryByRole('heading', { name: 'Processing Tiers' })).not.toBeInTheDocument();
  });

  it('renders a payload from an older server exactly without the new sections', () => {
    renderModel({
      input_price: 3,
      cached_input_price: 0.3,
      cache_write_5m_price: 3.75,
      cache_write_1h_price: 6,
      output_price: 15,
      tiers: [{ input_price: 6, output_price: 22.5, cached_input_price: 0.6, input_token_threshold: 200000 }],
    });
    for (const title of ['Processing Tiers', 'Regional Processing']) {
      expect(screen.queryByRole('heading', { name: title })).not.toBeInTheDocument();
    }
    expect(screen.queryByText('12-hour Cache Write')).not.toBeInTheDocument();
    expect(within(section('Cache Pricing')).getByText('1-hour Cache Write')).toBeInTheDocument();
    expect(tableText(section('Tiered Pricing'))).toEqual([
      ['Threshold', 'Input', 'Output', 'Cache Read'],
      ['Base', '$3.00', '$15.00', '$0.3'],
      ['Input ≥ 200K', '$6.00', '$22.50', '$0.6'],
    ]);
  });
});

describe('processing tiers under time-window pricing', () => {
  const base: ModelDisplayTariffData = {
    input_price: 4,
    cache_write_12h_price: 9,
    output_price: 20,
    service_tiers: [{ tier: 'flex', multiplier: 0.5, input_price: 2, output_price: 10 }],
  };
  const windowTariff: ModelDisplayTariffData = {
    input_price: 5,
    cache_write_12h_price: 12.5,
    output_price: 30,
    service_tiers: [{ tier: 'flex', multiplier: 0.5, input_price: 2.5, output_price: 15 }],
  };
  // The server rendered this payload before the window opened, and publishes locations only at the top level.
  const data: ModelDisplayData = {
    ...base,
    geo_multipliers: { us: 1.1 },
    time_windows: [
      {
        name: 'december',
        timezone: 'UTC',
        ranges: [{ start: '00:00', end: '00:00' }],
        date_from: '2026-12-01',
        overlay: { input_price: 5, cache_write_12h_price: 12.5, output_price: 30 },
        effective_pricing: windowTariff,
      },
    ],
  };

  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('switches to the live window tariff and lists the 12-hour price of the window and of the inactive base', () => {
    vi.setSystemTime(new Date('2026-12-02T12:00:00Z'));
    renderModel(data);
    const flex = within(section('Processing Tiers')).getByRole('group', { name: 'Flex' });
    expect(tableText(flex)[1]).toEqual(['Base', '$2.50', '$15.00']);
    expect(within(section('Cache Pricing')).getByText('$12.50')).toBeInTheDocument();
    const inactive = screen.getByRole('group', { name: 'Standard price (not in effect now)' });
    expect(within(inactive).getByText('12-hour Cache Write').nextElementSibling).toHaveTextContent('$9.00');
    const windows = section('Time-of-day Pricing');
    expect(within(windows).getByText('12-hour Cache Write').parentElement).toHaveTextContent('$12.50');
    expect(section('Regional Processing')).toHaveTextContent('us');
  });

  it('shows the base tier prices before the window opens', () => {
    vi.setSystemTime(new Date('2026-11-30T12:00:00Z'));
    renderModel(data);
    const flex = within(section('Processing Tiers')).getByRole('group', { name: 'Flex' });
    expect(tableText(flex)[1]).toEqual(['Base', '$2.00', '$10.00']);
  });
});

describe('processing tier translations', () => {
  it.each([
    ['en', en],
    ['es', es],
    ['fr', fr],
    ['ja', ja],
    ['zh', zh],
  ])('renders every label of the new sections from the %s locale', (locale, messages) => {
    const detail = messages.models.detail as Record<string, string>;
    const missing: string[] = [];
    /** tr resolves only shipped strings, so an English fallback cannot hide a missing key. */
    const tr = (key: string, _fallback: string, options?: Record<string, unknown>) => {
      if (!detail[key]) missing.push(key);
      return Object.entries(options ?? {}).reduce((text, [name, value]) => text.replace(`{{${name}}}`, String(value)), detail[key] ?? '');
    };
    const data: ModelDisplayData = {
      ...astra,
      service_tiers: [{ ...astra.service_tiers![1], ...fastTier, context_tiers_unpriced: true }, ...astra.service_tiers!.slice(1)],
      residency_multiplier: 1.1,
      geo_multipliers: { us: 1.1 },
    };
    const { container } = render(<PricingContent modelName="m" data={data} channelName="openai" tr={tr} locale={locale} />);
    expect(missing).toEqual([]);
    expect(container.textContent).not.toMatch(/\{\{|\}\}/);
    expect(container).toHaveTextContent(formatInstant(CHANGES_AT, locale));
    expect(screen.getByRole('heading', { name: detail.processing_tiers })).toBeInTheDocument();
    expect(screen.getAllByText(detail.cache_write_12h).length).toBeGreaterThan(1);
  });
});
