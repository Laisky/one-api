import { api } from '@/lib/api';
import { useCallback, useEffect, useRef, useState } from 'react';

/** ChannelModelCatalog maps a channel type ID to model names. */
export type ChannelModelCatalog = Record<number, string[]>;

/**
 * CHANNEL_MODELS_CATALOG_ENDPOINT returns the complete provider model catalog per channel type:
 * every model an adaptor serves, including models that need operator pricing before they are
 * admitted. It is the reference for model selector options and known Model Mapping targets.
 */
export const CHANNEL_MODELS_CATALOG_ENDPOINT = '/api/models';

/**
 * CHANNEL_DEFAULT_MODELS_ENDPOINT returns the zero-config default suggestions per channel type:
 * only models a channel can serve without operator pricing. It feeds the Fill actions only; it
 * never decides whether a model name is valid, and pricing readiness is checked separately.
 */
export const CHANNEL_DEFAULT_MODELS_ENDPOINT = '/api/models/defaults';

/**
 * ChannelDefaultModelsStatus describes the default suggestions the Fill actions use: `loading`
 * while a request is in flight, `ready` once they are known (the server's suggestions, or the
 * complete catalog when the server predates the endpoint), and `unavailable` after any other
 * failure, in which case Fill adds nothing until a retry loads them.
 */
export type ChannelDefaultModelsStatus = 'loading' | 'ready' | 'unavailable';

/**
 * ChannelDefaultModels is the settled outcome of one default suggestions request: the catalog Fill
 * uses when `ready`, or no catalog at all when `unavailable`.
 */
export type ChannelDefaultModels = { status: 'ready'; catalog: ChannelModelCatalog } | { status: 'unavailable' };

/**
 * parseChannelModelCatalog decodes the `data` object of a catalog response. It takes the raw value
 * and returns the catalog with non-numeric type keys, non-array entries, and blank model names
 * dropped, or null when the value is not an object.
 */
export const parseChannelModelCatalog = (data: unknown): ChannelModelCatalog | null => {
  if (!data || typeof data !== 'object' || Array.isArray(data)) return null;
  const catalog: ChannelModelCatalog = {};
  for (const [typeKey, models] of Object.entries(data as Record<string, unknown>)) {
    if (!Array.isArray(models)) continue;
    const typeId = Number(typeKey);
    if (!Number.isFinite(typeId)) continue;
    catalog[typeId] = models.filter((model): model is string => typeof model === 'string' && model.trim() !== '');
  }
  return catalog;
};

/**
 * requestChannelModelCatalog fetches one catalog endpoint. It takes the endpoint path and resolves
 * to the parsed catalog, or rejects with an Error describing a failed request, an unsuccessful
 * response, or a malformed body.
 */
const requestChannelModelCatalog = async (endpoint: string): Promise<ChannelModelCatalog> => {
  const response = await api.get(endpoint);
  const body = response?.data;
  if (!body || body.success !== true) {
    const message = typeof body?.message === 'string' && body.message !== '' ? body.message : 'unsuccessful response';
    throw new Error(message);
  }
  const catalog = parseChannelModelCatalog(body.data);
  if (catalog === null) {
    throw new Error('response has no catalog object');
  }
  return catalog;
};

/** describeError renders an unknown rejection reason as a plain string for console output. */
const describeError = (reason: unknown): string => (reason instanceof Error ? reason.message : String(reason));

/**
 * isEndpointNotFound reports whether a rejected request means the server has no such route: an
 * HTTP 404, which is how a one-api release that predates the endpoint answers an unknown /api path.
 * Network errors, other statuses, and unsuccessful or malformed bodies are not.
 */
const isEndpointNotFound = (reason: unknown): boolean =>
  typeof reason === 'object' && reason !== null && (reason as { response?: { status?: unknown } }).response?.status === 404;

/**
 * loadFullChannelModelCatalog requests the complete provider catalog. It resolves to the catalog,
 * or, after a string-only console error, to an empty catalog (so mapping target checks are skipped
 * rather than guessed); it never rejects.
 */
export const loadFullChannelModelCatalog = (): Promise<ChannelModelCatalog> =>
  requestChannelModelCatalog(CHANNEL_MODELS_CATALOG_ENDPOINT).catch((reason: unknown): ChannelModelCatalog => {
    console.error(`Error loading models catalog: ${describeError(reason)}`);
    return {};
  });

/**
 * loadChannelDefaultModels requests the default suggestions. It takes the pending or settled
 * complete catalog and resolves to `ready` with the suggestions; to `ready` with the complete
 * catalog once it settles when the server answers 404 (an older server without the endpoint); and
 * to `unavailable` after any other failure, so a transient error never makes Fill add models that
 * need operator pricing. Each failure logs one string-only console warning; it never rejects.
 */
export const loadChannelDefaultModels = async (fullSettled: Promise<ChannelModelCatalog>): Promise<ChannelDefaultModels> => {
  try {
    return { status: 'ready', catalog: await requestChannelModelCatalog(CHANNEL_DEFAULT_MODELS_ENDPOINT) };
  } catch (reason) {
    if (isEndpointNotFound(reason)) {
      console.warn(
        `[channel-models] server has no default model suggestions endpoint, Fill uses the complete catalog: ${describeError(reason)}`
      );
      return { status: 'ready', catalog: await fullSettled };
    }
    console.warn(`[channel-models] default model suggestions unavailable, Fill is disabled until they load: ${describeError(reason)}`);
    return { status: 'unavailable' };
  }
};

/**
 * ChannelModelCatalogsState is what useChannelModelCatalogs exposes: the complete catalog, the
 * default suggestions with their status, and retryDefaultModels, which requests the suggestions
 * again unless a request is already in flight.
 */
export interface ChannelModelCatalogsState {
  modelsCatalog: ChannelModelCatalog;
  defaultModelsCatalog: ChannelModelCatalog;
  defaultModelsStatus: ChannelDefaultModelsStatus;
  retryDefaultModels: () => Promise<void>;
}

/**
 * useChannelModelCatalogs loads the complete provider catalog and the default suggestions in
 * parallel on mount and publishes each as soon as its own request settles, so slow suggestions never
 * delay the complete catalog. It takes no parameters and returns the ChannelModelCatalogsState.
 */
export const useChannelModelCatalogs = (): ChannelModelCatalogsState => {
  // The complete provider catalog: model selector options and known Model Mapping targets.
  const [modelsCatalog, setModelsCatalog] = useState<ChannelModelCatalog>({});
  // The default suggestions the Fill actions use; only meaningful while the status is `ready`.
  const [defaultModelsCatalog, setDefaultModelsCatalog] = useState<ChannelModelCatalog>({});
  const [defaultModelsStatus, setDefaultModelsStatus] = useState<ChannelDefaultModelsStatus>('loading');
  const fullSettledRef = useRef<Promise<ChannelModelCatalog> | null>(null);
  const defaultsRequestRef = useRef<Promise<void> | null>(null);

  // requestDefaults runs one suggestions request at a time and publishes its outcome.
  const requestDefaults = useCallback((fullSettled: Promise<ChannelModelCatalog>): Promise<void> => {
    if (defaultsRequestRef.current) return defaultsRequestRef.current;
    setDefaultModelsStatus('loading');
    const request = loadChannelDefaultModels(fullSettled)
      .then((result) => {
        if (result.status === 'ready') setDefaultModelsCatalog(result.catalog);
        setDefaultModelsStatus(result.status);
      })
      .finally(() => {
        defaultsRequestRef.current = null;
      });
    defaultsRequestRef.current = request;
    return request;
  }, []);

  useEffect(() => {
    const fullSettled = loadFullChannelModelCatalog();
    fullSettledRef.current = fullSettled;
    fullSettled.then(setModelsCatalog);
    requestDefaults(fullSettled);
  }, [requestDefaults]);

  // retryDefaultModels reuses the complete catalog request started on mount for the 404 fallback.
  const retryDefaultModels = useCallback(() => requestDefaults(fullSettledRef.current ?? Promise.resolve({})), [requestDefaults]);

  return { modelsCatalog, defaultModelsCatalog, defaultModelsStatus, retryDefaultModels };
};
