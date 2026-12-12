/** AZURE_CHANNEL_TYPE is the Azure channel type; one Azure resource is one channel instance. */
export const AZURE_CHANNEL_TYPE = 3;

/** AZURE_SPEECH_MODELS lists the upstream names that route to Azure Speech on a Speech-enabled Azure channel. */
export const AZURE_SPEECH_MODELS: readonly string[] = ['azure-speech-openai', 'azure-speech-openai-hd'];

/**
 * azureSpeechEndpoint returns the trimmed Azure Speech endpoint of an Azure channel config. It
 * takes the channel type and config, and returns an empty string for every other channel type or
 * when no endpoint is set, which means the channel behaves exactly as before.
 */
export const azureSpeechEndpoint = (
  channelType: number | null | undefined,
  config: Record<string, unknown> | null | undefined
): string => {
  const value = config?.azure_speech_endpoint;
  if (channelType !== AZURE_CHANNEL_TYPE || typeof value !== 'string') return '';
  return value.trim();
};

/**
 * azureSpeechReadinessConfig returns the config JSON the pricing readiness check needs: only the
 * Speech endpoint of a Speech-enabled Azure channel, so no credential in the config leaves the
 * editor. It returns null when the channel has no Speech endpoint.
 */
export const azureSpeechReadinessConfig = (
  channelType: number | null | undefined,
  config: Record<string, unknown> | null | undefined
): string | null => {
  const endpoint = azureSpeechEndpoint(channelType, config);
  return endpoint === '' ? null : JSON.stringify({ azure_speech_endpoint: endpoint });
};
