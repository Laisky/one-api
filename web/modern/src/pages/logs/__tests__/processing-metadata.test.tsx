import { TooltipProvider } from '@/components/ui/tooltip';
import * as csvExport from '@/lib/export';
import { getCacheWriteSummaries, getProcessingSummary } from '@/lib/log-metadata';
import type { LogMetadata } from '@/types/log';
import { act, render, renderHook, screen } from '@testing-library/react';
import type { ReactElement, ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('@/lib/api', () => ({ api: { get: vi.fn() } }));
vi.mock('@/components/ui/notifications', () => ({ useNotifications: () => ({ notify: vi.fn() }) }));
vi.mock('@/components/ui/tooltip', () => {
  /** Passthrough renders tooltip content inline so its text can be asserted without hovering. */
  const Passthrough = ({ children }: { children: ReactNode }) => <>{children}</>;
  return { TooltipProvider: Passthrough, Tooltip: Passthrough, TooltipTrigger: Passthrough, TooltipContent: Passthrough };
});

import { createLogColumns, type LogRow } from '../logs-page-columns';
import { useLogExport } from '../useLogExport';

const fastMetadata: LogMetadata = {
  cache_write_tokens: { ephemeral_5m: 11, ephemeral_1h: 22, ephemeral_12h: 4096 },
  service_tier: 'priority',
  processing_multiplier: 2.2,
};

/** logRow builds a consume log with the supplied metadata. */
function logRow(uuid: string, metadata?: LogMetadata): LogRow {
  return { uuid, type: 2, created_at: 1790000000, model_name: 'gpt-6.2-astra', quota: 1, prompt_tokens: 5, completion_tokens: 7, metadata };
}

/** CompletionCell renders the completion column of the real log table definition for one row. */
function CompletionCell({ row }: { row: LogRow }) {
  const { t } = useTranslation();
  const columns = createLogColumns({ t, isAdminOrRoot: true, filterType: '0', testLogType: 5, renderLogTypeBadge: () => null });
  const column = columns.find((candidate) => 'accessorKey' in candidate && candidate.accessorKey === 'completion_tokens')!;
  const cell = column.cell as unknown as (context: { row: { original: LogRow } }) => ReactElement;
  return <TooltipProvider>{cell({ row: { original: row } })}</TooltipProvider>;
}

describe('processing facts in the log table', () => {
  it('lists 12-hour cache writes, the billed tier and its multiplier', () => {
    render(<CompletionCell row={logRow('a', fastMetadata)} />);
    expect(screen.getByText('Cache Write (12h): 4096')).toBeInTheDocument();
    expect(screen.getByText('Processing tier: Fast (priority)')).toBeInTheDocument();
    expect(screen.getByText('Price multiplier: 2.2x')).toBeInTheDocument();
  });

  it('shows no processing facts for a standard or older log', () => {
    render(<CompletionCell row={logRow('b', { cache_write_tokens: { ephemeral_5m: 11 } })} />);
    expect(screen.getByText('Cache Write (5m): 11')).toBeInTheDocument();
    expect(screen.getByText('Cache Write (12h): 0')).toBeInTheDocument();
    expect(screen.queryByText(/Processing tier/)).not.toBeInTheDocument();
    expect(screen.queryByText(/Price multiplier/)).not.toBeInTheDocument();
  });
});

describe('processing facts in the log export', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('writes the 12-hour writes, raw tier and raw multiplier under their own headers', async () => {
    const build = vi.spyOn(csvExport, 'buildCsvChunked');
    URL.createObjectURL = vi.fn(() => 'blob:processing');
    URL.revokeObjectURL = vi.fn();
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    const rows = [logRow('a', fastMetadata), logRow('b')];
    const { result } = renderHook(() => useLogExport({ resolveSelected: async () => rows }));
    await act(() => result.current.exportLogs());

    const [header, fast, standard] = build.mock.calls[0][0] as unknown[][];
    expect(fast).toHaveLength(header.length);
    /** value reads one exported column by its header. */
    const value = (row: unknown[], name: string) => row[header.indexOf(name)];
    expect(value(fast, 'Cache Write 1h Tokens')).toBe(22);
    expect(value(fast, 'Cache Write 12h Tokens')).toBe(4096);
    expect(value(fast, 'Total Tokens')).toBe(12);
    expect(value(fast, 'Billed Processing Tier')).toBe('priority');
    expect(value(fast, 'Price Multiplier')).toBe(2.2);
    expect(value(standard, 'Cache Write 12h Tokens')).toBe(0);
    expect(value(standard, 'Billed Processing Tier')).toBe('');
    expect(value(standard, 'Price Multiplier')).toBe('');
  });
});

describe('log metadata readers', () => {
  it('ignores values that are not usable numbers or names', () => {
    const malformed = {
      cache_write_tokens: { ephemeral_12h: '12' },
      service_tier: 3,
      processing_multiplier: Number.NaN,
    } as unknown as LogMetadata;
    expect(getCacheWriteSummaries(malformed)).toEqual({ fiveMinute: 0, oneHour: 0, twelveHour: 0 });
    expect(getProcessingSummary(malformed)).toEqual({});
    expect(getProcessingSummary({ service_tier: ' ', processing_multiplier: 0 })).toEqual({});
    expect(getProcessingSummary(undefined)).toEqual({});
  });

  it('keeps a multiplier that only the location caused', () => {
    expect(getProcessingSummary({ processing_multiplier: 1.1 })).toEqual({ multiplier: 1.1 });
  });
});
