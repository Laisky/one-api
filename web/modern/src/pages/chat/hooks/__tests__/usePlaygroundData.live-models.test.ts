import { act, renderHook, waitFor } from '@testing-library/react';
import type { TFunction } from 'i18next';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const mocks = vi.hoisted(() => ({
  get: vi.fn(),
  notify: vi.fn(() => 'notification'),
  load: vi.fn((_key: string, fallback: string) => fallback),
  save: vi.fn(),
  t: (key: string) => key,
}));

vi.mock('@/lib/api', () => ({ api: { get: mocks.get } }));
vi.mock('@/lib/utils', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/lib/utils')>();
  return { ...actual, loadFromStorage: mocks.load, saveToStorage: mocks.save };
});
vi.mock('@/components/ui/notifications', () => ({
  useNotifications: () => ({ notify: mocks.notify }),
}));
vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: mocks.t }),
}));

import { STORAGE_KEYS } from '@/lib/storage';
import { usePlaygroundData } from '../usePlaygroundData';
import { useModelAndTokenBrowser } from '../../playground/hooks/useModelAndTokenBrowser';

const modelIDs = ['gpt-live-1.2', 'gpt-live-1', 'gpt-live-transcribe', 'gpt-realtime', 'gpt-6-sol'];

function mockAPI(tokenModels: string) {
  mocks.get.mockImplementation(async (url: string) => {
    if (url.startsWith('/api/token/')) {
      return { data: { success: true, data: [{ key: 'fixture-token', name: 'test', status: 1, models: tokenModels }] } };
    }
    if (url === '/api/user/available_models') {
      return { data: { success: true, data: modelIDs } };
    }
    if (url === '/api/models/display') {
      return { data: { success: true, data: {
        mixed: { models: Object.fromEntries(modelIDs.map((id) => [id, {}])) },
        liveOnly: { models: { 'gpt-live-1.2': {} } },
      } } };
    }
    throw new Error('unexpected API route');
  });
}

const entryPoints = [
  { name: 'routed playground', useHook: usePlaygroundData },
  { name: 'modular model browser', useHook: () => useModelAndTokenBrowser({ t: mocks.t as unknown as TFunction, notify: mocks.notify }) },
];

describe.each(entryPoints)('$name Live transport selection', ({ useHook }) => {
  beforeEach(() => {
    mocks.get.mockReset();
    mocks.load.mockReset().mockImplementation((_key: string, fallback: string) => fallback);
    mocks.save.mockReset();
    mocks.notify.mockClear();
  });

  it.each(['token-restricted', 'user-entitlement'])('filters Live-only numeric models from %s and restores a valid selection', async (source) => {
    mockAPI(source === 'token-restricted' ? modelIDs.join(',') : '');
    mocks.load.mockImplementation((key: string, fallback: string) => key === STORAGE_KEYS.MODEL ? 'gpt-live-1.2' : fallback);
    const { result } = renderHook(useHook);

    await waitFor(() => {
      expect(result.current.isLoadingModels).toBe(false);
      expect(result.current.models.map((m) => m.id).sort()).toEqual(['gpt-6-sol', 'gpt-live-transcribe', 'gpt-realtime']);
      expect(result.current.selectedModel).not.toBe('gpt-live-1.2');
    });

    act(() => result.current.handleModelClear());
    expect(result.current.modelSuggestions.map((m) => m.key).sort()).toEqual(['gpt-6-sol', 'gpt-live-transcribe', 'gpt-realtime']);
    act(() => result.current.handleModelSelect('gpt-realtime'));
    expect(result.current.selectedModel).toBe('gpt-realtime');
    act(() => result.current.handleModelSelect('gpt-live-1.2'));
    expect(result.current.selectedModel).not.toBe('gpt-live-1.2');

    act(() => result.current.handleChannelSelect('liveOnly'));
    await waitFor(() => {
      expect(result.current.models).toEqual([]);
      expect(result.current.selectedModel).toBe('');
    });
  });
});
