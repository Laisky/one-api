import { cleanup, render, screen } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import en from '@/i18n/locales/en/models.json';
import es from '@/i18n/locales/es/models.json';
import fr from '@/i18n/locales/fr/models.json';
import ja from '@/i18n/locales/ja/models.json';
import zh from '@/i18n/locales/zh/models.json';

const mocks = vi.hoisted(() => ({ mobile: false }));

vi.mock('@/hooks/useResponsive', () => ({ useResponsive: () => ({ isMobile: mocks.mobile }) }));
vi.mock('@/components/ui/dialog', () => {
  /** Dialog renders its children only when the tested desktop modal is open. */
  const Dialog = ({ open, children }: { open: boolean; children: ReactNode }) => (open ? <div role="dialog">{children}</div> : null);
  /** Container preserves the content of a desktop dialog primitive for integration assertions. */
  const Container = ({ children }: { children: ReactNode }) => <div>{children}</div>;
  return { Dialog, DialogContent: Container, DialogHeader: Container, DialogTitle: Container, DialogDescription: Container };
});

import { ModelPricingModal, type ModelDisplayData } from './ModelPricingModal';

// The display payload the backend publishes for gpt-live-1 on a native OpenAI channel.
const gptLive: ModelDisplayData = {
  input_price: 0,
  cached_input_price: 0,
  output_price: 0,
  max_tokens: 0,
  context_length: 128000,
  input_modalities: ['audio', 'text'],
  output_modalities: ['audio', 'text'],
  supported_features: ['tools', 'streaming'],
  audio_pricing: { usd_per_second: 0.05 / 60, paused_usd_per_second: 0.02 / 60 },
};

// gpt-live-1.2 adds a $0.02/min video-input surcharge to active seconds that carry video.
const gptLiveVideo: ModelDisplayData = {
  ...gptLive,
  audio_pricing: { usd_per_second: 0.05 / 60, paused_usd_per_second: 0.02 / 60, video_input_usd_per_second: 0.02 / 60 },
};

/** modal renders the real pricing modal for one model. */
function modal(modelName: string, data: ModelDisplayData) {
  return <ModelPricingModal open onOpenChange={() => {}} modelName={modelName} data={data} channelName="openai" />;
}

describe('duration-priced session tariffs', () => {
  afterEach(cleanup);

  it.each([false, true])('renders active and standby rates per second and per minute, never token prices (mobile=%s)', (mobile) => {
    mocks.mobile = mobile;
    render(modal('gpt-live-1', gptLive));
    expect(screen.getAllByText('Active Rate')).toHaveLength(2);
    expect(screen.getAllByText('Standby Rate')).toHaveLength(2);
    expect(screen.getAllByText('per minute')).toHaveLength(2);
    expect(screen.getByText('$0.05')).toBeInTheDocument();
    expect(screen.getByText('$0.02')).toBeInTheDocument();
    expect(screen.queryByText('Video Input Surcharge')).not.toBeInTheDocument();
    expect(screen.queryByText('Text Token Pricing')).not.toBeInTheDocument();
    expect(screen.queryByText('Free')).not.toBeInTheDocument();
  });

  it.each([false, true])('renders the video-input surcharge per second and per minute when priced (mobile=%s)', (mobile) => {
    mocks.mobile = mobile;
    render(modal('gpt-live-1.2', gptLiveVideo));
    expect(screen.getAllByText('Video Input Surcharge')).toHaveLength(2);
    expect(screen.getAllByText('Active Rate')).toHaveLength(2);
    expect(screen.getAllByText('Standby Rate')).toHaveLength(2);
    expect(screen.getAllByText('per minute')).toHaveLength(3);
    expect(screen.getAllByText('per second')).toHaveLength(3);
    expect(screen.getByText('$0.05')).toBeInTheDocument();
    // Standby and the video-input surcharge are both $0.02/min.
    expect(screen.getAllByText('$0.02')).toHaveLength(2);
    expect(screen.queryByText('Text Token Pricing')).not.toBeInTheDocument();
    expect(screen.queryByText('Free')).not.toBeInTheDocument();
  });

  it('keeps the single base rate label and token prices for a token-and-duration model', () => {
    mocks.mobile = false;
    render(modal('whisper-1', { input_price: 6, output_price: 6, audio_pricing: { usd_per_second: 0.0001 } }));
    expect(screen.getAllByText('Base Rate')).toHaveLength(2);
    expect(screen.queryByText('Standby Rate')).not.toBeInTheDocument();
    expect(screen.getByText('$0.006')).toBeInTheDocument();
    expect(screen.getByText('Text Token Pricing')).toBeInTheDocument();
  });

  it('translates the duration labels in every locale', () => {
    for (const locale of [en, zh, es, fr, ja]) {
      const detail = locale.models.detail as Record<string, string>;
      for (const key of ['active_rate', 'standby_rate', 'per_minute', 'video_input_surcharge']) {
        expect(typeof detail[key]).toBe('string');
        expect(detail[key].length).toBeGreaterThan(0);
      }
    }
  });
});
