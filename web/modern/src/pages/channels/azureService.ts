/** AZURE_CHANNEL_TYPE is the existing Azure channel type that both Azure services share. */
export const AZURE_CHANNEL_TYPE = 3;

/** AZURE_SERVICE_SPEECH is the config.azure_service value that selects Azure Speech. */
export const AZURE_SERVICE_SPEECH = 'speech';

/** AZURE_SPEECH_MODELS lists the Speech targets this gateway can synthesize with. */
export const AZURE_SPEECH_MODELS: readonly string[] = ['azure-speech-openai', 'azure-speech-openai-hd'];

/** isAzureSpeechService reports whether a config.azure_service value selects Azure Speech. */
export const isAzureSpeechService = (value: unknown): boolean => value === AZURE_SERVICE_SPEECH;

/**
 * instanceModelCatalog returns the model names one channel instance can serve. It takes the
 * channel type, the channel config, and the per-type catalog. An Azure channel configured for
 * Azure Speech serves only the Speech targets; every other channel uses its type's catalog.
 */
export const instanceModelCatalog = (
  channelType: number | null | undefined,
  config: Record<string, unknown> | null | undefined,
  catalog: Record<number, string[]>
): string[] => {
  if (channelType === AZURE_CHANNEL_TYPE && isAzureSpeechService(config?.azure_service)) {
    return [...AZURE_SPEECH_MODELS];
  }
  return channelType === null || channelType === undefined ? [] : (catalog[channelType] ?? []);
};

/**
 * azureServiceReadinessConfig returns the config JSON the pricing readiness check needs: only the
 * Azure service of an Azure channel, so no credential stored in the config leaves the editor.
 * It returns null when the channel is not Azure or has no service set.
 */
export const azureServiceReadinessConfig = (
  channelType: number | null | undefined,
  config: Record<string, unknown> | null | undefined
): string | null => {
  const service = config?.azure_service;
  if (channelType !== AZURE_CHANNEL_TYPE || typeof service !== 'string' || service === '') return null;
  return JSON.stringify({ azure_service: service });
};
