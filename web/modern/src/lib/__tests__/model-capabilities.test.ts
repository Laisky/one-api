import { describe, expect, it } from 'vitest';

import { getModelCapabilities, isLiveSessionModel, isOpenAIMediumOnlyReasoningModel } from '../model-capabilities';

describe('model capabilities reasoning effort', () => {
  it('enables reasoning effort for OpenAI O series models', () => {
    const capabilities = getModelCapabilities('o3-mini');
    expect(capabilities.supportsReasoningEffort).toBe(true);
  });

  it('enables reasoning effort for GPT-5.1 chat models', () => {
    const capabilities = getModelCapabilities('gpt-5.1-chat-latest');
    expect(capabilities.supportsReasoningEffort).toBe(true);
  });

  it('keeps reasoning effort disabled for non-reasoning models', () => {
    const capabilities = getModelCapabilities('gpt-4o');
    expect(capabilities.supportsReasoningEffort).toBe(false);
  });
});

describe('isOpenAIMediumOnlyReasoningModel', () => {
  it('detects O-series models as medium-only', () => {
    expect(isOpenAIMediumOnlyReasoningModel('o4-mini')).toBe(true);
  });

  it('detects gpt-5.1 chat variants as medium-only', () => {
    expect(isOpenAIMediumOnlyReasoningModel('gpt-5.1-chat-preview')).toBe(true);
  });

  it('returns false for models that allow high reasoning effort', () => {
    expect(isOpenAIMediumOnlyReasoningModel('gpt-5-mini')).toBe(false);
  });
});

describe('isRealtime detection', () => {
  it('marks gpt-4o-realtime-preview as realtime', () => {
    expect(getModelCapabilities('gpt-4o-realtime-preview').isRealtime).toBe(true);
  });

  it('marks gpt-4o-mini-realtime-preview-2024-12-17 as realtime', () => {
    expect(getModelCapabilities('gpt-4o-mini-realtime-preview-2024-12-17').isRealtime).toBe(true);
  });

  it('marks dated gpt-4o-realtime-preview-2025-06-03 as realtime', () => {
    expect(getModelCapabilities('gpt-4o-realtime-preview-2025-06-03').isRealtime).toBe(true);
  });

  it('detects realtime case-insensitively', () => {
    expect(getModelCapabilities('GPT-4O-REALTIME-PREVIEW').isRealtime).toBe(true);
  });

  it('does not mark gpt-4o-mini as realtime', () => {
    expect(getModelCapabilities('gpt-4o-mini').isRealtime).toBe(false);
  });

  it('does not mark claude-sonnet-4-5 as realtime', () => {
    expect(getModelCapabilities('claude-sonnet-4-5').isRealtime).toBe(false);
  });

  it('does not mark o3-mini as realtime', () => {
    expect(getModelCapabilities('o3-mini').isRealtime).toBe(false);
  });

  it('returns isRealtime false for empty model name', () => {
    expect(getModelCapabilities('').isRealtime).toBe(false);
  });

  it('preserves vision capability for realtime gpt-4o models', () => {
    expect(getModelCapabilities('gpt-4o-realtime-preview').supportsVision).toBe(true);
  });
});

describe('Kimi K3 capabilities', () => {
  it('offers reasoning effort and hides the pinned sampling knobs', () => {
    const capabilities = getModelCapabilities('kimi-k3');
    expect(capabilities.supportsReasoningEffort).toBe(true);
    // K3 always thinks, so there is no on/off toggle to expose.
    expect(capabilities.supportsThinking).toBe(false);
    // Pinned upstream: showing these would promise control the model refuses.
    expect(capabilities.supportsTopP).toBe(false);
    expect(capabilities.supportsFrequencyPenalty).toBe(false);
    expect(capabilities.supportsPresencePenalty).toBe(false);
    expect(capabilities.supportsVision).toBe(true);
    expect(capabilities.supportsTools).toBe(true);
  });

  it('applies the same handling to provider-prefixed K3 ids', () => {
    expect(getModelCapabilities('moonshotai/kimi-k3').supportsReasoningEffort).toBe(true);
    expect(getModelCapabilities('moonshotai/Kimi-K3').supportsReasoningEffort).toBe(true);
    expect(getModelCapabilities('kimi/kimi-k3').supportsReasoningEffort).toBe(true);
  });

  it('leaves earlier Kimi generations unchanged', () => {
    expect(getModelCapabilities('kimi-k2.6').supportsReasoningEffort).toBe(false);
    expect(getModelCapabilities('moonshotai/kimi-k2.6').supportsReasoningEffort).toBe(false);
  });
});


describe('current native DeepSeek API capabilities', () => {
  for (const model of ['deepseek-flash', 'deepseek-v4-flash', 'deepseek-v4-flash-vision-exp', 'deepseek-v4-pro']) {
    for (const name of [model, model.toUpperCase(), `  ${model}  `]) {
      it(`offers gateway-supported controls for ${JSON.stringify(name)}`, () => {
        expect(getModelCapabilities(name)).toMatchObject({
          supportsTools: true,
          supportsThinking: false,
          supportsReasoningEffort: true,
          supportsLogprobs: true,
          supportsStop: true,
          supportsTopP: true,
          supportsTopK: false,
          supportsFrequencyPenalty: false,
          supportsPresencePenalty: false,
          supportsMaxCompletionTokens: false,
          supportsVision: model !== 'deepseek-v4-pro',
          isRealtime: false,
        });
      });
    }
  }

  it('preserves historical and self-hosted model handling', () => {
    for (const model of ['deepseek-chat', 'deepseek-reasoner', 'self-hosted-deepseek-flash', 'deepseek-v4-pro-preview']) {
      expect(getModelCapabilities(model)).toMatchObject({
        supportsTools: false,
        supportsThinking: false,
        supportsReasoningEffort: false,
        supportsLogprobs: false,
        supportsFrequencyPenalty: true,
        supportsPresencePenalty: true,
        supportsVision: false,
      });
    }
    expect(getModelCapabilities('deepseek-v3.1').supportsReasoningEffort).toBe(true);
  });

  it('preserves other-provider capability handling instead of matching a native suffix', () => {
    expect(getModelCapabilities('deepseek-ai/deepseek-v4-flash')).toMatchObject({
      supportsTools: true,
      supportsThinking: false,
      supportsReasoningEffort: false,
      supportsMaxCompletionTokens: true,
      supportsFrequencyPenalty: true,
      supportsPresencePenalty: true,
      supportsVision: false,
    });
  });
});

describe('GPT-Live session models', () => {
  it('recognizes GPT-Live session IDs but not the gpt-live-transcribe transcription model', () => {
    for (const name of ['gpt-live-1', 'gpt-live-1.1', 'gpt-live-1.2', 'GPT-Live-1.2']) {
      expect(isLiveSessionModel(name)).toBe(true);
    }
    for (const name of ['gpt-live-transcribe', 'gpt-realtime-2.1', 'gpt-4o', '']) {
      expect(isLiveSessionModel(name)).toBe(false);
    }
  });

  it('keeps GPT-Live out of the realtime playground and exposes only function calling', () => {
    const capabilities = getModelCapabilities('gpt-live-1.2');
    expect(capabilities.isRealtime).toBe(false);
    expect(capabilities.supportsTools).toBe(true);
    expect(capabilities.supportsVision).toBe(false);
    expect(capabilities.supportsTopP).toBe(false);
    expect(capabilities.supportsStop).toBe(false);
    expect(capabilities.supportsLogprobs).toBe(false);
    expect(capabilities.supportsReasoningEffort).toBe(false);
    // The transcription model keeps its existing OpenAI-family capabilities.
    expect(getModelCapabilities('gpt-live-transcribe').supportsStop).toBe(true);
  });
});
