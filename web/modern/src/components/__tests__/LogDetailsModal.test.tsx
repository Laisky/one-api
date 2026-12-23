import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { MemoryRouter } from 'react-router-dom';
import type { Mock } from 'vitest';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('@/components/ui/dialog', () => {
  const Dialog = ({ children }: { children: ReactNode }) => <>{children}</>;
  const DialogContent = ({ children, className }: { children: ReactNode; className?: string }) => (
    <div className={className}>{children}</div>
  );
  const DialogHeader = ({ children }: { children: ReactNode }) => <div>{children}</div>;
  const DialogTitle = ({ children }: { children: ReactNode }) => <div>{children}</div>;
  const DialogDescription = ({ children }: { children: ReactNode }) => <div>{children}</div>;
  return { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription };
});

vi.mock('@/components/ui/scroll-area', () => ({
  ScrollArea: ({ children, className }: { children: ReactNode; className?: string }) => <div className={className}>{children}</div>,
}));

vi.mock('@/components/ui/separator', () => ({
  Separator: ({ className }: { className?: string }) => <hr className={className} />,
}));

vi.mock('@/components/ui/tooltip', () => ({
  TooltipProvider: ({ children }: { children: ReactNode }) => <>{children}</>,
  Tooltip: ({ children }: { children: ReactNode }) => <>{children}</>,
  TooltipTrigger: ({ children }: { children: ReactNode }) => <>{children}</>,
  TooltipContent: ({ children }: { children: ReactNode }) => <>{children}</>,
}));

vi.mock('@/components/ui/alert', () => ({
  Alert: ({ children }: { children: ReactNode }) => <div>{children}</div>,
  AlertDescription: ({ children }: { children: ReactNode }) => <div>{children}</div>,
}));

vi.mock('@/components/ui/skeleton', () => ({
  Skeleton: ({ className }: { className?: string }) => <div className={className} data-testid="skeleton" />,
}));

const navigateMock = vi.fn();

vi.mock('react-router-dom', async (importOriginal) => {
  const actual = await importOriginal<typeof import('react-router-dom')>();
  return { ...actual, useNavigate: () => navigateMock };
});

vi.mock('@/lib/api', () => ({
  api: {
    get: vi.fn(),
    defaults: { withCredentials: true },
    interceptors: {
      request: { use: vi.fn() },
      response: { use: vi.fn() },
    },
  },
}));

import { api } from '@/lib/api';
import { LOG_TYPES } from '@/lib/constants/logs';
import { useAuthStore } from '@/lib/stores/auth';
import { formatTimestamp, renderQuota } from '@/lib/utils';
import type { LogEntry } from '@/types/log';
import { LogDetailsModal } from '../LogDetailsModal';

const apiGetMock = () => api.get as Mock;

type AuthUser = NonNullable<ReturnType<typeof useAuthStore.getState>['user']>;

const LOG_UUID = '018f0000-0000-7000-8000-000000000901';
const USER_UUID = '018f0000-0000-7000-8000-000000000101';
const TOKEN_UUID = '018f0000-0000-7000-8000-000000000301';
const CHANNEL_UUID = '018f0000-0000-7000-8000-000000000207';

const defaultUser: AuthUser = {
  id: 1,
  uuid: USER_UUID,
  username: 'fallback-user',
  role: 1,
  status: 1,
  quota: 1000,
  used_quota: 0,
  group: 'default',
};

const formatLatencyForTest = (ms?: number) => {
  if (!ms) return '-';
  if (ms < 1000) return `${ms}ms`;
  return `${(ms / 1000).toFixed(1)}s`;
};

const renderLogDetailsModal = (log: LogEntry) =>
  render(
    <MemoryRouter>
      <LogDetailsModal open onOpenChange={vi.fn()} log={log} />
    </MemoryRouter>
  );

describe('LogDetailsModal', () => {
  beforeEach(() => {
    localStorage.clear();
    act(() => {
      useAuthStore.setState({ user: defaultUser, token: 'token', isAuthenticated: true });
    });
    apiGetMock().mockReset();
    navigateMock.mockReset();
  });

  afterEach(() => {
    act(() => {
      useAuthStore.setState({ user: null, token: null, isAuthenticated: false });
    });
    localStorage.clear();
  });

  it('renders a detailed view that mirrors the logs table fields', async () => {
    const log: LogEntry = {
      uuid: LOG_UUID,
      user_uuid: USER_UUID,
      token_uuid: TOKEN_UUID,
      type: LOG_TYPES.CONSUME,
      created_at: 1_700_000_000,
      model_name: 'gpt-4',
      origin_model_name: 'public-alias',
      token_name: 'prod-token',
      username: '',
      channel_uuid: CHANNEL_UUID,
      channel_name: 'OpenAI Primary',
      quota: 5_000,
      prompt_tokens: 1_200,
      completion_tokens: 800,
      cached_prompt_tokens: 200,
      elapsed_time: 2_345,
      request_id: 'req-123',
      trace_id: '',
      content: 'Sample content',
      is_stream: true,
      system_prompt_reset: true,
      metadata: {
        cache_write_tokens: {
          ephemeral_5m: 100,
          ephemeral_1h: 60,
        },
      },
    };

    await act(async () => {
      renderLogDetailsModal(log);
    });

    expect(screen.getByText(/log entry details/i)).toBeInTheDocument();
    expect(screen.getAllByText(/consume/i).length).toBeGreaterThan(0);
    expect(screen.getAllByText(formatTimestamp(log.created_at)).length).toBeGreaterThan(0);
    expect(screen.getByText(renderQuota(log.quota))).toBeInTheDocument();
    expect(screen.getByText('gpt-4')).toBeInTheDocument();
    expect(screen.getByText('public-alias')).toBeInTheDocument();
    expect(screen.getByText(/requested model/i)).toBeInTheDocument();
    expect(screen.getByText('prod-token')).toBeInTheDocument();
    expect(screen.getByText('fallback-user')).toBeInTheDocument();
    expect(screen.getByText(LOG_UUID)).toBeInTheDocument();

    // Channel row: shows the channel name, links by channel UUID (no int id in the DTO).
    const channelButton = screen.getByRole('button', { name: /OpenAI Primary/ });
    expect(channelButton).toHaveAttribute('title', CHANNEL_UUID);
    fireEvent.click(channelButton);
    expect(navigateMock).toHaveBeenCalledWith(`/channels/edit/${CHANNEL_UUID}`);
    expect(screen.queryByText('12')).not.toBeInTheDocument();
    expect(screen.getByText(formatLatencyForTest(log.elapsed_time))).toBeInTheDocument();

    const promptInput = screen.getByText(/prompt tokens \(input\)/i).closest('div');
    expect(promptInput).toHaveTextContent('1200');

    const completionOutput = screen.getByText(/completion tokens \(output\)/i).closest('div');
    expect(completionOutput).toHaveTextContent('800');

    const cacheWrite5m = screen.getByText(/cache write 5m tokens/i).closest('div');
    expect(cacheWrite5m).toHaveTextContent('100');

    const cacheWrite1h = screen.getByText(/cache write 1h tokens/i).closest('div');
    expect(cacheWrite1h).toHaveTextContent('60');

    const totalTokens = screen.getByText(/total tokens/i).closest('div');
    expect(totalTokens).toHaveTextContent('2000');

    expect(screen.getByText('Stream')).toBeInTheDocument();
    expect(screen.getByText('System Reset')).toBeInTheDocument();
    expect(screen.getByText(/req-123/)).toBeInTheDocument();
    expect(screen.getByText(/tracing data is not available/i)).toBeInTheDocument();
    expect(screen.getByText(/ephemeral_5m/i)).toBeInTheDocument();
  });

  it.each(['legacy', 'buffered', 'same millisecond', 'stream', 'zero body'] as const)('renders trace details with %s timing', async (scenario) => {
    const buffered = scenario === 'buffered' || scenario === 'same millisecond' || scenario === 'zero body';
    const firstClient = scenario === 'same millisecond' ? 1_750 : 1_900;
    const bodyComplete = scenario === 'stream' ? 2000 : scenario === 'zero body' ? 1500 : 1750;
    const log: LogEntry = {
      uuid: LOG_UUID,
      user_uuid: USER_UUID,
      token_uuid: TOKEN_UUID,
      type: LOG_TYPES.CONSUME,
      created_at: 1_700_100_000,
      model_name: 'claude-v3',
      token_name: 'trace-token',
      username: 'trace-user',
      channel_uuid: CHANNEL_UUID,
      channel_name: 'Anthropic Primary',
      quota: 2_000,
      prompt_tokens: 600,
      completion_tokens: 400,
      cached_prompt_tokens: 0,
      elapsed_time: 3_000,
      request_id: 'req-trace',
      trace_id: 'trace-abc',
      metadata: {},
    };

    const traceResponse = {
      success: true,
      data: {
        id: 11,
        trace_id: 'trace-abc',
        url: '/v1/chat/completions',
        method: 'POST',
        body_size: 256,
        status: 200,
        created_at: 1_700_100_000,
        updated_at: 1_700_100_001,
        timestamps: {
          request_received: 1_700_100_000_000,
          request_forwarded: 1_700_100_000_050,
          first_upstream_response: 1_700_100_001_500,
          first_client_response: 1_700_100_000_000 + firstClient,
          ...(scenario !== 'legacy' && { upstream_completed: 1_700_100_000_000 + bodyComplete }),
          request_completed: 1_700_100_002_200,
        },
        durations: {
          processing_time: 50,
          upstream_response_time: 1_450,
          response_processing_time: firstClient - 1500,
          ...(scenario !== 'legacy' && { upstream_body_time: bodyComplete - 1500 }),
          ...(buffered && { relay_after_upstream_time: firstClient - bodyComplete }),
          ...(bodyComplete >= firstClient && { streaming_time: bodyComplete - firstClient }),
          total_time: 2_200,
        },
        log: {
          uuid: LOG_UUID,
          user_uuid: USER_UUID,
          username: 'trace-user',
          content: '',
          type: LOG_TYPES.CONSUME,
        },
      },
    };

    apiGetMock().mockResolvedValue({ data: traceResponse } as any);

    await act(async () => {
      renderLogDetailsModal(log);
    });

    await waitFor(() => {
      expect(apiGetMock()).toHaveBeenCalledWith('/api/trace/trace-abc', expect.objectContaining({ signal: expect.any(AbortSignal) }));
    });

    expect(await screen.findByText(/request information/i)).toBeInTheDocument();
    expect(screen.getByText('POST')).toBeInTheDocument();
    expect(screen.getByText('200')).toBeInTheDocument();
    expect(screen.getByText(/total request time/i)).toBeInTheDocument();
    expect(screen.getAllByText(/request received/i).length).toBeGreaterThan(0);
    switch (scenario) {
      case 'buffered':
        expect(screen.getByText('250ms')).toBeInTheDocument();
        expect(screen.getByText('150ms')).toBeInTheDocument();
        expect(screen.queryByText('400ms')).not.toBeInTheDocument();
        break;
      case 'same millisecond':
        expect(screen.getAllByText(/^(Upstream Completed|First Client Response)$/i)
          .map((label) => [label.textContent, label.parentElement?.textContent?.match(/\+\d+ms$/)?.[0]]))
          .toEqual([['Upstream Completed', '+250ms'], ['First Client Response', '+0ms']]);
        break;
      case 'stream':
        expect(screen.getByText('100ms')).toBeInTheDocument();
        expect(screen.queryByText('500ms')).not.toBeInTheDocument();
        break;
      case 'zero body':
        expect(screen.getByText('0ms')).toBeInTheDocument();
        break;
      case 'legacy':
        expect(screen.getByText('400ms')).toBeInTheDocument();
        break;
    }
  });

  it('explains that an expected sampled or external trace is not retained locally', async () => {
    const log: LogEntry = {
      uuid: LOG_UUID,
      user_uuid: USER_UUID,
      type: LOG_TYPES.CONSUME,
      created_at: 1_700_100_000,
      model_name: 'claude-v3',
      token_name: 'trace-token',
      username: 'trace-user',
      channel_uuid: CHANNEL_UUID,
      quota: 2_000,
      prompt_tokens: 600,
      completion_tokens: 400,
      cached_prompt_tokens: 0,
      elapsed_time: 3_000,
      request_id: 'req-trace-not-retained',
      trace_id: 'trace-not-retained-locally',
      metadata: {},
    };
    apiGetMock().mockResolvedValue({
      data: {
        success: true,
        data: {
          availability: 'not_retained_locally',
          trace_id: log.trace_id,
        },
      },
    } as any);

    await act(async () => {
      renderLogDetailsModal(log);
    });

    expect(await screen.findByText(/trace data was not retained locally/i)).toBeInTheDocument();
    expect(screen.queryByText(/failed to load trace information/i)).not.toBeInTheDocument();
  });

  it.each([
    ['MANAGE', LOG_TYPES.MANAGE],
    ['SYSTEM', LOG_TYPES.SYSTEM],
    ['TEST', LOG_TYPES.TEST],
    ['TOPUP', LOG_TYPES.TOPUP],
  ])('fetches trace data for %s logs when trace_id is present (regression: not CONSUME-gated)', async (_label, type) => {
    const log: LogEntry = {
      uuid: LOG_UUID,
      user_uuid: USER_UUID,
      type,
      created_at: 1_700_200_000,
      model_name: '',
      token_name: '',
      username: 'trace-any',
      channel_uuid: CHANNEL_UUID,
      quota: 0,
      prompt_tokens: 0,
      completion_tokens: 0,
      cached_prompt_tokens: 0,
      elapsed_time: 100,
      request_id: 'req-any',
      trace_id: 'trace-any',
      metadata: {},
    };

    apiGetMock().mockResolvedValue({
      data: {
        success: true,
        data: {
          id: 12,
          trace_id: 'trace-any',
          url: '/api/channel/test/3',
          body_size: 0,
          method: 'GET',
          status: 200,
          created_at: 1_700_200_000,
          updated_at: 1_700_200_001,
          timestamps: {},
          durations: { total_time: 100 },
          log: { uuid: LOG_UUID, user_uuid: USER_UUID, username: 'trace-any', content: '', type },
        },
      },
    } as any);

    await act(async () => {
      renderLogDetailsModal(log);
    });

    await waitFor(() => {
      expect(apiGetMock()).toHaveBeenCalledWith('/api/trace/trace-any', expect.objectContaining({ signal: expect.any(AbortSignal) }));
    });
  });

  it('does not fetch trace data when trace_id is empty regardless of log type', async () => {
    const log: LogEntry = {
      uuid: LOG_UUID,
      user_uuid: USER_UUID,
      type: LOG_TYPES.CONSUME,
      created_at: 1_700_300_000,
      model_name: 'gpt-4',
      token_name: 't',
      username: 'u',
      channel_uuid: CHANNEL_UUID,
      quota: 0,
      prompt_tokens: 0,
      completion_tokens: 0,
      cached_prompt_tokens: 0,
      elapsed_time: 0,
      request_id: '',
      trace_id: '',
      metadata: {},
    };

    apiGetMock().mockResolvedValue({ data: { success: true, data: null } } as any);

    await act(async () => {
      renderLogDetailsModal(log);
    });

    expect(apiGetMock()).not.toHaveBeenCalled();
  });
  it('falls back to the channel UUID when no channel name is provided', async () => {
    const log: LogEntry = {
      uuid: LOG_UUID,
      user_uuid: USER_UUID,
      type: LOG_TYPES.CONSUME,
      created_at: 1_700_400_000,
      model_name: 'gpt-4',
      token_name: 't',
      username: 'u',
      channel_uuid: CHANNEL_UUID,
      quota: 0,
      trace_id: '',
      metadata: {},
    };

    await act(async () => {
      renderLogDetailsModal(log);
    });

    const channelButton = screen.getByRole('button', { name: new RegExp(CHANNEL_UUID) });
    fireEvent.click(channelButton);
    expect(navigateMock).toHaveBeenCalledWith(`/channels/edit/${CHANNEL_UUID}`);
  });

  it('still supports legacy rows that only carry the integer channel id', async () => {
    const log: LogEntry = {
      id: 5,
      type: LOG_TYPES.CONSUME,
      created_at: 1_700_500_000,
      model_name: 'gpt-4',
      token_name: 't',
      username: 'u',
      channel: 12,
      quota: 0,
      trace_id: '',
      metadata: {},
    };

    await act(async () => {
      renderLogDetailsModal(log);
    });

    const channelButton = screen.getByRole('button', { name: /^12$/ });
    fireEvent.click(channelButton);
    expect(navigateMock).toHaveBeenCalledWith('/channels/edit/12');
  });

  it('omits the channel link when the log has no channel reference', async () => {
    const log: LogEntry = {
      uuid: LOG_UUID,
      user_uuid: USER_UUID,
      type: LOG_TYPES.TOPUP,
      created_at: 1_700_600_000,
      model_name: '',
      username: 'u',
      quota: 0,
      trace_id: '',
      metadata: {},
    };

    await act(async () => {
      renderLogDetailsModal(log);
    });

    expect(screen.queryByText(CHANNEL_UUID)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Copy ID' })).not.toBeInTheDocument();
    expect(navigateMock).not.toHaveBeenCalled();
  });

  /** processingLog builds a consume log whose metadata carries the supplied billing facts. */
  const processingLog = (metadata: LogEntry['metadata']): LogEntry => ({
    uuid: LOG_UUID,
    type: LOG_TYPES.CONSUME,
    created_at: 1_790_000_000,
    model_name: 'gpt-6.2-astra',
    quota: 1,
    trace_id: '',
    metadata,
  });

  it('shows 12-hour cache writes, the billed processing tier and its multiplier', async () => {
    await act(async () => {
      renderLogDetailsModal(
        processingLog({ cache_write_tokens: { ephemeral_12h: 4096 }, service_tier: 'priority', processing_multiplier: 2.2 })
      );
    });

    expect(screen.getByText('Cache Write 12h Tokens').closest('div')).toHaveTextContent('4096');
    expect(screen.getByText('Billed Processing Tier').closest('div')).toHaveTextContent('Fast (priority)');
    expect(screen.getByText('Price Multiplier').closest('div')).toHaveTextContent('2.2x');
  });

  it('names Claude fast speed and keeps the server name of an unknown tier', async () => {
    const { rerender } = render(<></>);
    for (const [tier, label] of [
      ['speed:fast', 'Fast mode'],
      ['reserved-capacity', 'reserved-capacity'],
    ]) {
      await act(async () => {
        rerender(
          <MemoryRouter>
            <LogDetailsModal open onOpenChange={vi.fn()} log={processingLog({ service_tier: tier })} />
          </MemoryRouter>
        );
      });
      expect(screen.getByText('Billed Processing Tier').closest('div')).toHaveTextContent(label);
      expect(screen.queryByText('Price Multiplier')).not.toBeInTheDocument();
    }
  });

  it('shows no processing tier for a standard or older log', async () => {
    await act(async () => {
      renderLogDetailsModal(processingLog({ cache_write_tokens: { ephemeral_5m: 100 } }));
    });

    expect(screen.getByText('Cache Write 5m Tokens').closest('div')).toHaveTextContent('100');
    expect(screen.getByText('Cache Write 12h Tokens').closest('div')).toHaveTextContent(/Tokens0$/);
    expect(screen.queryByText('Billed Processing Tier')).not.toBeInTheDocument();
    expect(screen.queryByText('Price Multiplier')).not.toBeInTheDocument();
  });
});
