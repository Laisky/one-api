import { useNotifications } from '@/components/ui/notifications';
import { api } from '@/lib/api';
import { buildCsvChunked, mapWithConcurrency } from '@/lib/export';
import { getCacheWriteSummaries, getProcessingSummary } from '@/lib/log-metadata';
import { formatTimestamp, renderQuota } from '@/lib/utils';
import { mapInChunks } from '@/lib/yield';
import { useCallback, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';

import { formatLatency, logRef, type LogRow } from './logs-page-columns';
import { logTypeTranslationKey, type ExportTracePayload } from './log-types';

/** UseLogExportOptions resolves the explicitly selected authorized records before CSV construction. */
export interface UseLogExportOptions {
  resolveSelected: () => Promise<LogRow[]>;
}

/** UseLogExportResult is the hook's public surface. */
export interface UseLogExportResult {
  exporting: boolean;
  exportLogs: () => Promise<void>;
}

/**
 * useLogExport builds and downloads a CSV of the selected log snapshot. Row formatting and CSV
 * serialization run in time-boxed slices that yield to the main thread, so large exports stay responsive.
 *
 * @param options - the filtered set to export.
 * @returns the export state and its trigger.
 */
export function useLogExport(options: UseLogExportOptions): UseLogExportResult {
  const { resolveSelected } = options;
  const { notify } = useNotifications();
  const inFlight = useRef(false);
  const { t } = useTranslation();
  const [exporting, setExporting] = useState(false);

  const getLogTypeLabelText = useCallback((typeValue: number) => t(`logs.types.${logTypeTranslationKey(typeValue)}`), [t]);

  const exportLogs = useCallback(async () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setExporting(true);
    try {
      const exportData = await resolveSelected();
      const logsWithTrace = exportData.filter((log) => log.trace_id?.trim());
      const traceEntries = await mapWithConcurrency(logsWithTrace, async (log) => {
        const ref = logRef(log);
        try {
          const traceResponse = await api.get(`/api/trace/log/${ref}`);
          if (traceResponse.data?.success === false) {
            return {
              logId: ref,
              trace: { error: traceResponse.data?.message || t('logs.details.load_failed') } as ExportTracePayload | { error: string },
            };
          }

          return {
            logId: ref,
            trace: (traceResponse.data?.data as ExportTracePayload | undefined) ?? null,
          };
        } catch (_error) {
          return {
            logId: ref,
            trace: { error: t('logs.details.load_failed') } as ExportTracePayload | { error: string },
          };
        }
      });
      const tracesByLogId = new Map<string | number, ExportTracePayload | { error: string } | null>(
        traceEntries.map((entry) => [entry.logId, entry.trace])
      );

      const csvHeaders = [
        t('logs.details.recorded_at'),
        t('logs.details.type'),
        t('logs.details.log_id'),
        t('logs.details.model'),
        t('logs.details.origin_model'),
        t('logs.details.token'),
        t('logs.details.user'),
        t('logs.details.channel'),
        t('logs.details.quota'),
        t('logs.details.quota_raw'),
        t('logs.details.prompt_tokens_input'),
        t('logs.details.completion_tokens_output'),
        t('logs.details.prompt_tokens_cached'),
        t('logs.details.cache_write_5m'),
        t('logs.details.cache_write_1h'),
        t('logs.details.cache_write_12h'),
        t('logs.details.total_tokens'),
        t('logs.details.service_tier'),
        t('logs.details.processing_multiplier'),
        t('logs.details.latency'),
        t('logs.details.request_id'),
        t('logs.details.trace_id'),
        t('logs.details.stream'),
        t('logs.details.system_reset'),
        t('logs.details.content'),
        t('logs.details.metadata'),
        t('logs.details.tracing'),
      ];
      // Up to 10,000 rows are formatted and serialized here; both passes yield to the main thread on a
      // 50ms budget so the page stays responsive while the CSV is assembled.
      const csvData = await mapInChunks(exportData, (log) => {
        const { fiveMinute, oneHour, twelveHour } = getCacheWriteSummaries(log.metadata);
        const { serviceTier, multiplier } = getProcessingSummary(log.metadata);
        const totalTokens = (log.prompt_tokens ?? 0) + (log.completion_tokens ?? 0);
        const tracePayload = tracesByLogId.get(logRef(log)) ?? null;
        return [
          formatTimestamp(log.created_at),
          `${getLogTypeLabelText(log.type)} (${log.type})`,
          logRef(log),
          log.model_name,
          log.origin_model_name || '',
          log.token_name || '',
          log.username || '',
          log.channel_uuid || log.channel || '',
          renderQuota(log.quota),
          log.quota,
          log.prompt_tokens || 0,
          log.completion_tokens || 0,
          log.cached_prompt_tokens || 0,
          fiveMinute,
          oneHour,
          twelveHour,
          totalTokens,
          serviceTier ?? '',
          multiplier ?? '',
          formatLatency(log.elapsed_time, t('logs.labels.not_available')),
          log.request_id || '',
          log.trace_id || '',
          Boolean(log.is_stream),
          Boolean(log.system_prompt_reset),
          log.content || '',
          log.metadata ?? null,
          tracePayload,
        ];
      });

      const csv = await buildCsvChunked([csvHeaders, ...csvData]);
      const blob = new Blob([csv], { type: 'text/csv' });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `logs_${new Date().toISOString().split('T')[0]}.csv`;
      a.click();
      URL.revokeObjectURL(url);
    } catch (error) {
      notify({
        type: 'error',
        message:
          (error as { response?: { data?: { message?: string } } }).response?.data?.message ||
          (error as Error)?.message ||
          t('table_selection.failed'),
      });
    } finally {
      inFlight.current = false;
      setExporting(false);
    }
  }, [resolveSelected, notify, t, getLogTypeLabelText]);

  return { exporting, exportLogs };
}
