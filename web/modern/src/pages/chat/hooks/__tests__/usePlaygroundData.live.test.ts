import { STORAGE_KEYS } from '@/lib/storage';
import { act, renderHook, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const mocks = vi.hoisted(() => ({
  get: vi.fn<(url: string) => Promise<{ data: unknown }>>(),
  notify: vi.fn(),
}));

vi.mock('@/lib/api', () => ({ api: { get: mocks.get } }));

vi.mock('@/components/ui/notifications', () => ({
  /** useNotifications exposes the notify spy so error toasts can be asserted. */
  useNotifications: () => ({ notify: mocks.notify, dismiss: vi.fn() }),
}));

import { usePlaygroundData } from '../usePlaygroundData';

// The last two translate or transcribe audio and hold no conversation either.
const LIVE_MODELS = ['gpt-live-1', 'gpt-live-1.1', 'gpt-live-1.2', 'gpt-realtime-translate', 'gpt-realtime-whisper'];
const CHAT_MODELS = ['gpt-4o', 'gpt-live-transcribe', 'gpt-realtime-2.1'];

/**
 * serveModels scripts the playground's API calls for one enabled token.
 * @param tokenModels - The token's CSV allow-list; empty means every user model.
 * @param channels - Model IDs per channel, as /api/models/display reports them.
 */
function serveModels(tokenModels: string, channels: Record<string, string[]>) {
  mocks.get.mockImplementation(async (url) => {
    if (url.startsWith('/api/token/')) {
      return { data: { success: true, data: [{ id: 1, key: 'key-1', name: 'main', status: 1, models: tokenModels }] } };
    }
    if (url === '/api/user/available_models') {
      return { data: { success: true, data: [...LIVE_MODELS, ...CHAT_MODELS] } };
    }
    if (url === '/api/models/display') {
      const data = Object.fromEntries(
        Object.entries(channels).map(([name, ids]) => [name, { models: Object.fromEntries(ids.map((id) => [id, {}])) }])
      );
      return { data: { success: true, data } };
    }
    throw new Error(`unexpected request ${url}`);
  });
}

/** renderSettled mounts the hook and waits until its model list has loaded. */
async function renderSettled() {
  const view = renderHook(() => usePlaygroundData());
  await waitFor(() => {
    expect(view.result.current.isLoadingChannels).toBe(false);
    expect(view.result.current.models.length).toBeGreaterThan(0);
  });
  return view;
}

describe('usePlaygroundData GPT-Live session models', () => {
  beforeEach(() => {
    localStorage.clear();
    mocks.get.mockReset();
    mocks.notify.mockReset();
  });

  for (const [name, tokenModels] of [
    ['an unrestricted token', ''],
    ['a token allow-list', [...LIVE_MODELS, ...CHAT_MODELS].join(',')],
  ]) {
    it(`never offers them for ${name}, with or without channel metadata`, async () => {
      for (const channels of [{}, { 'openai:main': [...LIVE_MODELS, ...CHAT_MODELS] }] as Record<string, string[]>[]) {
        serveModels(tokenModels, channels);
        const { result, unmount } = await renderSettled();

        expect(result.current.models.map((model) => model.id).sort()).toEqual(CHAT_MODELS);
        act(() => result.current.handleModelQueryChange('gpt-live'));
        expect(result.current.modelSuggestions.map((option) => option.key)).toEqual(['gpt-live-transcribe']);
        unmount();
      }
    });
  }

  it('replaces a GPT-Live model remembered from an earlier visit', async () => {
    localStorage.setItem(STORAGE_KEYS.MODEL, JSON.stringify('gpt-live-1.2'));
    serveModels('', { 'openai:main': [...LIVE_MODELS, ...CHAT_MODELS] });
    const { result } = await renderSettled();

    await waitFor(() => expect(result.current.selectedModel).toBe('gpt-4o'));
  });

  it('offers no model for a channel that serves only GPT-Live sessions', async () => {
    serveModels('', { 'openai:live': LIVE_MODELS, 'openai:main': CHAT_MODELS });
    const { result } = await renderSettled();

    act(() => result.current.handleChannelSelect('openai:live'));
    await waitFor(() => expect(result.current.models).toEqual([]));
    expect(result.current.selectedModel).toBe('');
    expect(mocks.notify).toHaveBeenCalledWith(expect.objectContaining({ type: 'error' }));
  });
});
