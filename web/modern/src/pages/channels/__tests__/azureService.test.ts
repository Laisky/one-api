import { describe, expect, it } from 'vitest';

import { AZURE_SPEECH_MODELS, azureServiceReadinessConfig, instanceModelCatalog, isAzureSpeechService } from '../azureService';

const catalog: Record<number, string[]> = { 3: ['gpt-4o', 'tts-1'], 1: ['gpt-4o'] };

describe('azureService', () => {
  it('recognizes only the exact Speech value', () => {
    expect(isAzureSpeechService('speech')).toBe(true);
    for (const value of ['', 'Speech', 'speach', undefined, null]) {
      expect(isAzureSpeechService(value)).toBe(false);
    }
  });

  it('offers only the Speech targets on an Azure Speech instance', () => {
    expect(instanceModelCatalog(3, { azure_service: 'speech' }, catalog)).toEqual([...AZURE_SPEECH_MODELS]);
  });

  it('keeps the type catalog for legacy Azure and other channel types', () => {
    expect(instanceModelCatalog(3, {}, catalog)).toEqual(['gpt-4o', 'tts-1']);
    expect(instanceModelCatalog(3, { azure_service: '' }, catalog)).toEqual(['gpt-4o', 'tts-1']);
    expect(instanceModelCatalog(1, { azure_service: 'speech' }, catalog)).toEqual(['gpt-4o']);
    expect(instanceModelCatalog(null, {}, catalog)).toEqual([]);
  });

  it('sends only the Azure service to the readiness check', () => {
    expect(azureServiceReadinessConfig(3, { azure_service: 'speech', ak: 'secret' })).toBe('{"azure_service":"speech"}');
    expect(azureServiceReadinessConfig(3, { azure_service: 'speach' })).toBe('{"azure_service":"speach"}');
    expect(azureServiceReadinessConfig(3, {})).toBeNull();
    expect(azureServiceReadinessConfig(3, { azure_service: '' })).toBeNull();
    expect(azureServiceReadinessConfig(33, { azure_service: 'speech' })).toBeNull();
  });
});
