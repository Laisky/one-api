import { api } from '@/lib/api';
import { act, renderHook, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { useChannelForm } from '../hooks/useChannelForm';
import { expectSubmittedConfig, otherOverrideCases } from './otherOverrideFixture';

vi.mock('@/components/ui/notifications', () => ({
  useNotifications: () => ({ notify: vi.fn() }),
}));

vi.mock('@/lib/api', () => ({
  api: {
    get: vi.fn(),
    post: vi.fn(),
    put: vi.fn(),
  },
}));

vi.mock('react-router-dom', () => ({
  useNavigate: () => vi.fn(),
  useParams: () => ({ id: '1' }),
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: (key: string) => key }),
}));

const mockApiGet = vi.mocked(api.get);
const mockApiPost = vi.mocked(api.post);
const mockApiPut = vi.mocked(api.put);

/**
 * mockStoredChannel serves the editor's GET requests for one stored channel. The config is the
 * text GET /api/channel/:id returns, which the backend serves in canonical form.
 */
const mockStoredChannel = (type: number, other: string, config: string) => {
  mockApiGet.mockImplementation((url: string) => {
    if (url.startsWith('/api/channel/1')) {
      return Promise.resolve({
        data: {
          success: true,
          data: {
            id: 1,
            type,
            name: 'Stored channel',
            key: '',
            models: 'gpt-4o',
            base_url: 'https://example.openai.azure.com',
            other,
            group: 'default',
            config,
            tooling: '{}',
          },
        },
      });
    }
    if (url.startsWith('/api/models/defaults')) {
      return Promise.resolve({ data: { success: true, data: { [type]: ['gpt-4o'] } } });
    }
    if (url.startsWith('/api/models')) {
      return Promise.resolve({ data: { success: true, data: { [type]: ['gpt-4o'] } } });
    }
    if (url.startsWith('/api/channel/default-pricing')) {
      return Promise.resolve({ data: { success: true, data: { model_configs: '{}', tooling: '{}' } } });
    }
    if (url.startsWith('/api/channel/metadata')) {
      return Promise.resolve({ data: { success: true, data: { default_base_url: '' } } });
    }
    return Promise.resolve({ data: { success: false } });
  });
};

describe('channel editor binding of the legacy other field to its typed config override', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockApiPost.mockResolvedValue({ data: { success: true, message: '', data: { gaps: [] } } });
    mockApiPut.mockResolvedValue({ data: { success: true, message: '' } });
  });

  it('covers every channel type the relay applies an override of other to', () => {
    expect(new Set(otherOverrideCases.map((testCase) => testCase.type))).toEqual(new Set([3, 17, 18, 21]));
    expect(otherOverrideCases.length).toBeGreaterThanOrEqual(12);
  });

  it.each(otherOverrideCases.map((testCase) => [testCase.name, testCase] as const))(
    '%s: displays the effective value and submits the contract payload',
    async (_name, testCase) => {
      mockStoredChannel(testCase.type, testCase.stored.other, testCase.served_config);

      const { result } = renderHook(() => useChannelForm());
      await waitFor(() => {
        expect(result.current.loading).toBe(false);
      });

      // The single visible field shows what the relay actually sends upstream.
      expect(result.current.form.getValues('other')).toBe(testCase.displayed);

      await act(async () => {
        if (testCase.edit === null) {
          // An unrelated save: the administrator changes something else and leaves the field alone.
          result.current.form.setValue('name', 'Renamed channel', { shouldDirty: true });
        } else {
          result.current.form.setValue('other', testCase.edit, { shouldDirty: true });
        }
        await result.current.form.handleSubmit(result.current.onSubmit)();
      });

      expect(mockApiPut).toHaveBeenCalledTimes(1);
      const body = mockApiPut.mock.calls[0][1] as { other: unknown; config: string };
      expect(body.other).toBe(testCase.payload.other);
      expectSubmittedConfig(testCase, JSON.parse(body.config) as Record<string, unknown>);
    }
  );

  it('keeps the legacy Azure default for a channel that stores neither other nor an override', async () => {
    mockStoredChannel(3, '', '{"future_backend_key":"kept"}');

    const { result } = renderHook(() => useChannelForm());
    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });
    expect(result.current.form.getValues('other')).toBe('');

    await act(async () => {
      await result.current.form.handleSubmit(result.current.onSubmit)();
    });

    const body = mockApiPut.mock.calls[0][1] as { other: unknown; config: string };
    expect(body.other).toBe('2024-03-01-preview');
    const submittedConfig = JSON.parse(body.config) as Record<string, unknown>;
    expect(submittedConfig).not.toHaveProperty('api_version');
    expect(submittedConfig.future_backend_key).toBe('kept');
  });

  it('keeps clearing every typed override when the channel type changes', async () => {
    mockStoredChannel(3, '2024-02-01', '{"future_backend_key":"kept","api_version":"2024-10-21"}');

    const { result } = renderHook(() => useChannelForm());
    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });
    expect(result.current.form.getValues('other')).toBe('2024-10-21');

    act(() => {
      result.current.requestTypeChange(1);
    });
    act(() => {
      result.current.confirmTypeChange();
    });
    await act(async () => {
      await result.current.form.handleSubmit(result.current.onSubmit)();
    });

    expect(mockApiPut).toHaveBeenCalledTimes(1);
    const body = mockApiPut.mock.calls[0][1] as { type: number; other: unknown; config: string };
    expect(body.type).toBe(1);
    expect(body.other).toBe('');
    const submittedConfig = JSON.parse(body.config) as Record<string, unknown>;
    expect(submittedConfig).not.toHaveProperty('api_version');
    expect(submittedConfig.future_backend_key).toBe('kept');
  });
});
