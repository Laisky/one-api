import { render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';

const { getMock } = vi.hoisted(() => ({ getMock: vi.fn() }));

vi.mock('@/lib/api', () => ({ api: { get: getMock } }));
vi.mock('@/hooks/useResponsive', () => ({
  useResponsive: () => ({ isMobile: false, isTablet: false, isDesktop: true, isLarge: true }),
}));

import { ModelsPage } from './ModelsPage';

/** rowCells returns the cells of the table row for a model. */
async function rowCells(modelName: string): Promise<string[]> {
  const name = await screen.findByText(modelName);
  return within(name.closest('tr')!)
    .getAllByRole('cell')
    .map((cell) => cell.textContent ?? '');
}

describe('ModelsPage duration-priced models', () => {
  afterEach(() => getMock.mockReset());

  it('never lists a duration-only session as free, while a truly free model stays free', async () => {
    getMock.mockResolvedValue({
      data: {
        success: true,
        data: {
          openai: {
            models: {
              'gpt-live-1.2': {
                input_price: 0,
                cached_input_price: 0,
                output_price: 0,
                audio_pricing: { usd_per_second: 0.05 / 60, paused_usd_per_second: 0.02 / 60, video_input_usd_per_second: 0.02 / 60 },
              },
              'paused-only-session': {
                input_price: 0,
                cached_input_price: 0,
                output_price: 0,
                audio_pricing: { paused_usd_per_second: 0.0003 },
              },
              'video-surcharge-only-session': {
                input_price: 0,
                cached_input_price: 0,
                output_price: 0,
                audio_pricing: { video_input_usd_per_second: 0.0003 },
              },
              'free-model': { input_price: 0, cached_input_price: 0, output_price: 0 },
            },
          },
        },
      },
    });
    render(
      <MemoryRouter>
        <ModelsPage />
      </MemoryRouter>
    );
    expect((await rowCells('gpt-live-1.2')).slice(1, 4)).toEqual(['—', '—', '—']);
    expect((await rowCells('paused-only-session')).slice(1, 4)).toEqual(['—', '—', '—']);
    expect((await rowCells('video-surcharge-only-session')).slice(1, 4)).toEqual(['—', '—', '—']);
    expect((await rowCells('free-model')).slice(1, 4)).toEqual(['Free', 'Free', 'Free']);
  });
});
